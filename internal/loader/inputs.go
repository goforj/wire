package loader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/version"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

// The strongest invalidation wins across all inputs in the request.
type cacheState int

const (
	rediscover cacheState = iota
	checkImports
	regenerate
	refresh
	unchanged
)

type discoveryInputs struct {
	Config         map[string]string
	Bindings       *nativeInputs
	Links          map[string]string
	Absent         []string
	Dirs           []discoveryDirMeta
	Files          []sourceInput
	GOARCH         string
	SameGoVersion  bool
	RecheckBodies  bool
	LauncherDigest string
	// Only fresh listings need these checks. Cache hits use Config.
	mainModules  map[string]*goListModule
	standalone   *modfile.File
	replacements map[module.Version]module.Version
	launcherDeps []*packageMeta
}

type discoveryDirMeta struct {
	Path      string
	Recursive bool
	Entries   []string
	Output    string
	Expected  string
	Observed  string
}

type sourceRole uint8

const (
	ignored sourceRole = iota
	dependency
	target
)

type sourceInput struct {
	Path                                   string
	Role                                   sourceRole
	Changed, BodyOnly                      bool
	Content, Header, Imports, Declarations string
	// New and modified inputs can be parsed directly from the checked bytes.
	// Unchanged hits need only the fingerprint, even for large generated files.
	source     []byte
	checkBuild bool
}

// captureInputs records Go's active files and nearby candidates. Removing a
// build constraint can activate a file without changing its directory entry.
func captureInputs(ctx context.Context, req goListRequest, meta map[string]*packageMeta) (discoveryInputs, bool) {
	var inputs discoveryInputs
	if req.bindings != nil && !inputs.captureBindings(ctx, req, meta) {
		return inputs, false
	}
	root := detectModuleRoot(req.WD)
	modules := map[string]bool{root: true}
	dirs := map[string]bool{}
	files := map[string]sourceRole{}
	for _, m := range meta {
		if m == nil || m.Error != nil {
			return inputs, false
		}
		// GOPATH searches vendor directories above each importer. A new
		// package can shadow a dependency anywhere along that search path.
		if !m.DepOnly && m.Module == nil {
			return inputs, false
		}
		if m.DepOnly && !isLocalSourcePackage(root, m) {
			if m.verifyFiles {
				inputs.launcherDeps = append(inputs.launcherDeps, m)
			}
			continue
		}
		// Go resolves the package through its import directory. Watching only
		// the resolved files misses a symlink that moves to another checkout.
		if m.ImportDir != "" {
			inputs.trackLink(m.ImportDir, m.Dir)
		}
		// C headers and compiler flags can affect types without a Go edit.
		if m.needsGeneratedGo() && inputs.Bindings == nil {
			return inputs, false
		}
		if mod := localSourceModule(m.Module); mod != nil {
			modules[mod.Dir] = true
		}
		dirs[m.Dir] = false
		role := target
		if m.DepOnly {
			role = dependency
		}
		for _, path := range m.GoFiles {
			files[path] = role
		}
		for _, path := range m.CgoFiles {
			files[path] = role
		}
	}
	if !inputs.captureDirs(req, dirs, files) {
		return inputs, false
	}
	// Named files can bypass Go's usual filename filters. Never reuse a
	// selection if the directory scan could not account for every active file.
	if len(files) > 0 || len(inputs.Files) == 0 || !inputs.captureConfig(req, modules) {
		return inputs, false
	}
	ok := inputs.captureAlternatives(meta)
	return inputs, ok
}

// trackLink invalidates the selection if a path starts resolving to a
// different checkout or Go installation.
func (in *discoveryInputs) trackLink(path, resolved string) {
	if in.Links == nil {
		in.Links = make(map[string]string)
	}
	in.Links[path] = resolved
}

// captureDirs scans wildcard roots first so matching packages and empty
// directories share one pass. A partial pattern like ./app... starts at ".".
func (in *discoveryInputs) captureDirs(req goListRequest, dirs map[string]bool, files map[string]sourceRole) bool {
	var pending []string
	for _, pattern := range req.Patterns {
		switch pattern {
		case "all", "std", "cmd":
			return false
		}
		prefix, _, wildcard := strings.Cut(filepath.ToSlash(pattern), "...")
		if !wildcard {
			continue
		}
		if !strings.HasPrefix(prefix, "./") {
			return false
		}
		pending = append(pending, canonicalLoaderPath(filepath.Join(req.WD, filepath.Dir(prefix))))
	}
	add := func(dir string, recursive bool) bool {
		if dirs[dir] {
			return true
		}
		dm, ok := statDiscoveryDir(dir, recursive)
		if !ok {
			return false
		}
		_, selected := dirs[dir]
		dirs[dir] = true
		in.Dirs = append(in.Dirs, dm)
		for _, name := range dm.Entries {
			path := filepath.Join(dir, name)
			if name == "vendor/" {
				// Go can match the package named vendor itself. Observe its
				// files without walking the vendored dependencies below it.
				if !dirs[path] {
					dirs[path] = false
				}
			} else if strings.HasSuffix(name, "/") {
				pending = append(pending, path)
			} else if strings.HasSuffix(name, ".go") {
				in.Files = append(in.Files, sourceInput{
					Path: path, Role: files[path],
					checkBuild: selected && !strings.HasSuffix(name, "_test.go"),
				})
				delete(files, path)
			}
		}
		return true
	}
	for len(pending) > 0 {
		dir := pending[0]
		pending = pending[1:]
		if !add(dir, true) {
			return false
		}
	}
	for dir := range dirs {
		if !add(dir, false) {
			return false
		}
	}
	return true
}

// selectionChanged checks for saves during discovery. Build tags can switch
// the selected files even when a tool restores their original timestamps.
func (in *discoveryInputs) selectionChanged(ctx context.Context, req goListRequest, bc *build.Context, start time.Time, before map[string]string) bool {
	changed := func(path string) bool {
		info, err := os.Stat(path)
		return err != nil || !info.ModTime().Before(start)
	}
	for path, digest := range in.Config {
		if digest != before[path] {
			return true
		}
	}
	if bc == nil {
		bc = req.selectedContext(ctx)
	}
	// Read sources after the last Go command. A save during that command
	// can change the provider without changing the file timestamp.
	if bc == nil || in.checkSources(false) == rediscover || !in.matchesBuild(ctx, *bc) {
		return true
	}
	for _, dir := range in.Dirs {
		if changed(dir.Path) {
			return true
		}
	}
	for _, f := range in.Files {
		if changed(f.Path) {
			return true
		}
	}
	return false
}

// selectedContext verifies the Go command's build tags against the SDK
// and target used for discovery. The built-in unsafe package has no
// imports, so Go can report this context without traversing the graph.
func (req goListRequest) selectedContext(ctx context.Context) *build.Context {
	const format = `{{context.GOROOT}}
{{context.GOOS}}/{{context.GOARCH}}
{{join context.ReleaseTags " "}}
{{join context.ToolTags " "}}
{{context.CgoEnabled}}
{{join context.BuildTags "\n"}}`
	out, err := goCommand(ctx, req, "list", "-f", format, "-tags="+wireBuildTags(req.Tags), "unsafe").Output()
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if err != nil || len(lines) < 6 || lines[5] != "wireinject" {
		return nil
	}
	if req.resolvePath(lines[0]) != req.active.GOROOT || lines[1] != req.active.GOOS+"/"+req.active.GOARCH {
		return nil
	}
	active := build.Default
	active.GOROOT = req.active.GOROOT
	active.GOOS, active.GOARCH = req.active.GOOS, req.active.GOARCH
	active.BuildTags = lines[5:]
	active.ReleaseTags = strings.Fields(lines[2])
	if n := len(active.ReleaseTags); n == 0 || active.ReleaseTags[n-1] != version.Lang(req.active.GOVERSION) {
		return nil
	}
	active.ToolTags = strings.Fields(lines[3])
	active.CgoEnabled, err = strconv.ParseBool(lines[4])
	if err != nil || active.CgoEnabled != (req.active.CGO_ENABLED == "1") {
		return nil
	}
	return &active
}

// matchesBuild verifies every selected and ignored file under one build
// context so conflicting file sets cannot be combined in a cached request.
func (in *discoveryInputs) matchesBuild(ctx context.Context, bc build.Context) bool {
	if len(in.launcherDeps) > 0 {
		g := moduleGraph{build: bc}
		if err := scanPackages(ctx, in.launcherDeps, g.verifyDependencyFiles); err != nil {
			debugf(ctx, "loader.discovery.dependency=%q", err)
			return false
		}
	}
	for _, f := range in.Files {
		if !f.checkBuild {
			continue
		}
		bc.OpenFile = func(string) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(f.source)), nil
		}
		if match, err := bc.MatchFile(filepath.Split(f.Path)); err != nil || match != (f.Role != ignored) {
			return false
		}
	}
	return true
}

// configChanged checks the files and paths that determine which packages
// Go selects. Discovery can reveal links outside the original module.
func (in *discoveryInputs) configChanged() bool {
	if b := in.Bindings; b != nil && b.digest() != b.Digest {
		return true
	}
	for _, path := range in.Absent {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			return true
		}
	}
	for path, resolved := range in.Links {
		if current, err := filepath.EvalSymlinks(path); err != nil || current != resolved {
			return true
		}
	}
	for path, digest := range in.Config {
		if current, ok := configDigest(path); !ok || current != digest {
			return true
		}
	}
	return false
}

// validate reuses Go's package selection only when build inputs and package
// membership still agree with the listing that produced the cached bytes.
func (in *discoveryInputs) validate() cacheState {
	if in.configChanged() {
		return rediscover
	}
	if len(in.Dirs) == 0 && len(in.Files) == 0 {
		return unchanged
	}
	state := in.checkSources(true)
	if in.RecheckBodies && state == refresh {
		return regenerate
	}
	return state
}

// markChanges lets a successful generation recheck a dependency by itself
// only when every edit in that package preserved its declarations.
func (in *discoveryInputs) markChanges(meta map[string]*packageMeta, generated bool) {
	declChanged := make(map[string]bool)
	for _, file := range in.Files {
		if file.Changed {
			dir := filepath.Dir(file.Path)
			declChanged[dir] = declChanged[dir] || !file.BodyOnly
		}
	}
	for _, m := range meta {
		declarations, edited := declChanged[m.Dir]
		m.bodyChanged = edited && !declarations && generated && in.Bindings == nil
		m.sourceChanged = edited && !m.bodyChanged
	}
}

// sameImports checks only packages with edited files. Adding an import to a
// second file in a package need not select the entire dependency graph again.
func (c *CachedRequest[T]) sameImports() bool {
	dirs := make(map[string]bool)
	for _, f := range c.inputs.Files {
		if f.Role != ignored && f.source != nil {
			dirs[filepath.Dir(f.Path)] = true
		}
	}
	d := c.Discovery()
	for _, m := range d.meta {
		if _, edited := dirs[m.Dir]; !edited {
			continue
		}
		// Go adds imports to generated bindings. An edit to any of their
		// original inputs always requires a fresh selection.
		if (c.inputs.Bindings == nil || !c.inputs.Bindings.Local[m.Dir]) && !d.matchesImports(m) {
			return false
		}
		dirs[m.Dir] = false
	}
	for _, missing := range dirs {
		if missing {
			return false
		}
	}
	return true
}

// matchesImports reads the selected files through the same snapshot used for
// generation. Losing the last use of an import requires fresh discovery too.
func (d *DiscoverySnapshot) matchesImports(m *packageMeta) bool {
	if len(m.GoFiles) == 0 || len(m.ImportMap) != 0 || m.needsGeneratedGo() {
		return false
	}
	imports := make(map[string]bool)
	for _, path := range m.GoFiles {
		if _, ok := d.sources[path]; !ok {
			return false
		}
		src, err := d.readSource(path)
		if err != nil || d.stale.Load() {
			return false
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ImportsOnly)
		if err != nil {
			return false
		}
		for _, imp := range file.Imports {
			name, err := strconv.Unquote(imp.Path.Value)
			if err != nil || name == "C" {
				return false
			}
			imports[name] = true
		}
	}
	return slices.Equal(slices.Sorted(maps.Keys(imports)), m.Imports)
}

// checkSources limits parallelism to avoid filesystem contention. On a hit,
// each worker can verify every unchanged file with one scratch buffer.
func (in *discoveryInputs) checkSources(checkDirs bool) cacheState {
	workers := min(runtime.GOMAXPROCS(0), 4)
	states := make([]cacheState, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			var buf []byte
			if checkDirs {
				for i := w; i < len(in.Dirs); i += workers {
					if !matchesDiscoveryDir(&in.Dirs[i]) {
						return
					}
				}
				buf = make([]byte, 32<<10)
			}
			state := unchanged
			for i := w; i < len(in.Files); i += workers {
				f := &in.Files[i]
				if checkDirs {
					sum, err := fileDigest(f.Path, buf)
					if err != nil {
						return
					}
					if f.Content == string(sum) {
						f.source = nil
						continue
					}
				}
				// On an edit, fingerprint the exact bytes kept for the checker.
				state = min(state, f.check())
				if state == rediscover {
					return
				}
			}
			states[w] = state
		})
	}
	wg.Wait()
	return slices.Min(states)
}

// fileDigest streams large Go and native inputs without allocating their size
// on every validation pass.
func fileDigest(path string, buf []byte) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	// Hide File.WriteTo so io.CopyBuffer uses the shared scratch space.
	if _, err := io.CopyBuffer(h, struct{ io.Reader }{f}, buf); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// check distinguishes changes to Go's file selection, generated output, and
// dependency bodies that Wire never copies into an injector.
func (f *sourceInput) check() cacheState {
	src, err := os.ReadFile(f.Path)
	if err != nil {
		return rediscover
	}
	content := sha256.Sum256(src)
	if f.Content == string(content[:]) {
		f.source = nil
		return unchanged
	}
	if f.Role != ignored || f.checkBuild {
		f.source = src
	}
	mode := parser.ImportsOnly
	if f.Role == dependency {
		mode = parser.SkipObjectResolution
	}
	fs := token.NewFileSet()
	file, err := parser.ParseFile(fs, f.Path, src, mode)
	if err != nil && f.Role != ignored {
		return rediscover
	}
	header, imports, decls := content, "", string(content[:])
	if err == nil {
		positions := fs.File(file.Pos())
		end := positions.Offset(file.Name.End())
		if n := len(file.Imports); n > 0 {
			digest := sha256.Sum256(src[end:positions.Offset(file.Imports[n-1].End())])
			imports = string(digest[:])
		}
		if f.checkBuild {
			f.checkBuild = f.needsBuildCheck(file, src[:positions.Offset(file.Package)])
		}
		header = sha256.Sum256(src[:end])
		if f.Role == dependency {
			sum := sha256.New()
			start := 0
			for _, d := range file.Decls {
				if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
					sum.Write(src[start : positions.Offset(fn.Body.Lbrace)+1])
					start = positions.Offset(fn.Body.Rbrace)
				}
			}
			sum.Write(src[start:])
			decls = string(sum.Sum(nil))
		}
	}
	if f.Header != "" && f.Header != string(header[:]) {
		return rediscover
	}
	state := refresh
	if f.Role != ignored {
		// A later body edit must never hide an earlier signature change.
		f.BodyOnly = f.Role == dependency && f.Declarations == decls && (!f.Changed || f.BodyOnly)
		f.Changed = f.Changed || f.Content != ""
		if f.Declarations != decls {
			state = regenerate
		}
	}
	if f.Header != "" && f.Imports != imports {
		if f.Role == ignored {
			return rediscover
		}
		state = checkImports
	}
	f.Header, f.Imports, f.Content, f.Declarations = string(header[:]), imports, string(content[:]), decls
	return state
}

// needsBuildCheck skips unconditional active files and files excluded by
// importing C. MatchFile alone cannot tell whether Go enabled cgo.
func (f *sourceInput) needsBuildCheck(file *ast.File, prefix []byte) bool {
	if f.Role != ignored {
		return bytes.Contains(prefix, []byte("go:build")) || bytes.Contains(prefix, []byte("+build"))
	}
	for _, imp := range file.Imports {
		if path, _ := strconv.Unquote(imp.Path.Value); path == "C" {
			return false
		}
	}
	return true
}

// statDiscoveryDir tracks package candidates without reacting to editor files.
func statDiscoveryDir(path string, recursive bool) (discoveryDirMeta, bool) {
	m := discoveryDirMeta{Path: path, Recursive: recursive}
	entries, err := os.ReadDir(path)
	if err != nil {
		return m, false
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		switch {
		case e.IsDir():
			if recursive && name != "testdata" {
				m.Entries = append(m.Entries, name+"/")
			}
		case isSWIGFile(name):
			// A new binding can add Go declarations without a .go edit.
			return m, false
		case name == "go.mod", strings.HasSuffix(name, ".go"):
			// Even an explicit package can be defined by a test file alone.
			m.Entries = append(m.Entries, name)
		}
	}
	return m, true
}

// matchesDiscoveryDir permits a newly written injector only when it is the
// sole addition and its contents match the output excluded by !wireinject.
func matchesDiscoveryDir(m *discoveryDirMeta) bool {
	current, ok := statDiscoveryDir(m.Path, m.Recursive)
	if !ok {
		return false
	}
	names := current.Entries
	if slices.Equal(names, m.Entries) {
		return true
	}
	if m.Output == "" || len(names) != len(m.Entries)+1 {
		return false
	}
	i := slices.Index(names, m.Output)
	if i < 0 || !slices.Equal(slices.Delete(names, i, i+1), m.Entries) {
		return false
	}
	digest, err := hashFileContent(filepath.Join(m.Path, m.Output))
	if err != nil || digest != m.Expected && digest != m.Observed {
		return false
	}
	// A diff can change the expected injector without writing it. Remember
	// the last verified bytes on disk until a later generation replaces them.
	m.Observed = digest
	return true
}
