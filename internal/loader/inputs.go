package loader

import (
	"bytes"
	"crypto/sha256"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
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
	Config map[string]string
	Links  map[string]string
	Dirs   []discoveryDirMeta
	Files  []sourceInput
	goenv  []string
	// Only fresh listings need these checks. Cache hits use Config.
	required     map[string]string
	replacements map[module.Version]module.Version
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
	Changed                                bool
	Content, Header, Imports, Declarations string
	// New and modified inputs can be parsed directly from the checked bytes.
	// Unchanged hits need only the fingerprint, even for large generated files.
	source     []byte
	checkBuild bool
}

// captureInputs records Go's active files and nearby candidates. Removing a
// build constraint can activate a file without changing its directory entry.
func captureInputs(req goListRequest, meta map[string]*packageMeta) (discoveryInputs, bool) {
	var inputs discoveryInputs
	root := detectModuleRoot(req.WD)
	modules := map[string]bool{root: true}
	dirs := map[string]bool{}
	files := map[string]sourceRole{}
	for _, m := range meta {
		if m == nil || m.Error != nil {
			return inputs, false
		}
		if m.DepOnly && localSourceModule(m.Module) == nil && !isWorkspacePackage(root, m.Dir) {
			continue
		}
		// Go resolves the package through its import directory. Watching only
		// the resolved files misses a symlink that moves to another checkout.
		if m.ImportDir != "" {
			if inputs.Links == nil {
				inputs.Links = make(map[string]string)
			}
			inputs.Links[m.ImportDir] = m.Dir
		}
		// C headers and compiler flags can affect types without a Go edit.
		if len(m.CgoFiles) > 0 {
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
	}
	if !inputs.captureDirs(req, dirs, files) {
		return inputs, false
	}
	// Named files can bypass Go's usual filename filters. Never reuse a
	// selection if the directory scan could not account for every active file.
	if len(files) > 0 || len(inputs.Files) == 0 || !inputs.captureConfig(req, modules) {
		return inputs, false
	}
	return inputs, inputs.checkSources(false) != rediscover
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

// captureConfig includes local replacements, the active workspace, and
// absent files that would change Go's search if they were created.
func (in *discoveryInputs) captureConfig(req goListRequest, modules map[string]bool) bool {
	config := map[string]string{}
	in.Config = config
	in.replacements = make(map[module.Version]module.Version)
	if !in.captureMainModule(detectModuleRoot(req.WD)) {
		return false
	}
	for dir := range modules {
		for _, name := range []string{"go.mod", "go.sum", "vendor/modules.txt"} {
			config[filepath.Join(dir, name)] = ""
		}
	}
	// A new module between a provider and its module root can make an
	// existing import disappear without any change in the provider directory.
	for _, dir := range in.Dirs {
		for parent := filepath.Dir(dir.Path); !modules[dir.Path] && !modules[parent]; parent = filepath.Dir(parent) {
			mod := filepath.Join(parent, "go.mod")
			if _, seen := config[mod]; seen || parent == filepath.Dir(parent) {
				break
			}
			config[mod] = ""
		}
	}
	env := req.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	goenv := envValue(env, "GOENV")
	if goenv == "" {
		if dir, err := os.UserConfigDir(); err == nil {
			goenv = filepath.Join(dir, "go", "env")
		}
	}
	if goenv != "" && goenv != "off" {
		config[goenv] = ""
		// Indirect workspace and flag files require Go's own resolution.
		if data, err := os.ReadFile(goenv); err == nil {
			for line := range strings.Lines(string(data)) {
				if strings.HasPrefix(line, "GOWORK=") || strings.HasPrefix(line, "GOFLAGS=") && indirectFlags(line) {
					return false
				}
				switch key, _, _ := strings.Cut(line, "="); key {
				case "GOOS", "GOARCH", "CGO_ENABLED":
					in.goenv = append(in.goenv, strings.TrimRight(line, "\r\n"))
				}
			}
		}
	}
	work := envValue(env, "GOWORK")
	if work == "" || work == "auto" {
		for dir := canonicalLoaderPath(req.WD); ; dir = filepath.Dir(dir) {
			work = filepath.Join(dir, "go.work")
			config[work] = ""
			if _, err := os.Stat(work); err == nil || dir == filepath.Dir(dir) {
				break
			}
		}
	}
	if work != "off" && !in.captureWorkspace(work) {
		return false
	}
	for path := range config {
		digest, ok := configDigest(path)
		if !ok {
			return false
		}
		config[path] = digest
	}
	return true
}

// captureMainModule includes local replacements before Go selects their
// packages. A replacement can change the version of a transitive dependency.
func (in *discoveryInputs) captureMainModule(dir string) bool {
	path := filepath.Join(dir, "go.mod")
	in.Config[path] = ""
	in.Config[filepath.Join(dir, "go.sum")] = ""
	data, err := os.ReadFile(path)
	if err != nil {
		return os.IsNotExist(err)
	}
	file, err := modfile.Parse(path, data, nil)
	if err != nil {
		return false
	}
	// Only compare direct requirements of the requesting module. Workspace
	// siblings can legitimately require different versions.
	if in.required == nil {
		in.required = make(map[string]string, len(file.Require))
		for _, req := range file.Require {
			in.required[req.Mod.Path] = req.Mod.Version
		}
	}
	in.captureReplacements(dir, file.Replace)
	return true
}

// matchesModules catches a module switch undone before Wire fingerprints
// the configuration. Go owns selection, so an unverifiable result stays uncached.
func (in *discoveryInputs) matchesModules(meta map[string]*packageMeta) bool {
	for _, pkg := range meta {
		m := pkg.Module
		if m == nil || m.Main {
			continue
		}
		if v := in.required[m.Path]; v != "" && v != m.Version {
			return false
		}
		want, ok := in.replacements[module.Version{Path: m.Path, Version: m.Version}]
		if !ok {
			want = in.replacements[module.Version{Path: m.Path}]
		}
		var got module.Version
		if r := m.Replace; r != nil {
			got = module.Version{Path: r.Path, Version: r.Version}
			if r.Version == "" {
				got.Path = filepath.Clean(r.Dir)
			}
		}
		if got != want {
			return false
		}
	}
	return true
}

// captureReplacements resolves local paths from the file declaring them.
// In workspaces Go can report the same path relative to a different root.
func (in *discoveryInputs) captureReplacements(root string, replacements []*modfile.Replace) {
	for _, r := range replacements {
		target := r.New
		if target.Version == "" {
			target.Path = filepath.Clean(target.Path)
			if !filepath.IsAbs(target.Path) {
				target.Path = filepath.Join(root, target.Path)
			}
			in.Config[filepath.Join(target.Path, "go.mod")] = ""
			in.Config[filepath.Join(target.Path, "go.sum")] = ""
		}
		in.replacements[r.Old] = target
	}
}

// captureWorkspace includes modules outside the import graph because their
// requirements and replacements can change which version Go selects.
func (in *discoveryInputs) captureWorkspace(work string) bool {
	in.Config[work] = ""
	data, err := os.ReadFile(work)
	if err != nil {
		return os.IsNotExist(err)
	}
	file, err := modfile.ParseWork(work, data, nil)
	if err != nil {
		return false
	}
	root := filepath.Dir(work)
	in.Config[work+".sum"] = ""
	in.Config[filepath.Join(root, "vendor", "modules.txt")] = ""
	for _, use := range file.Use {
		dir := use.Path
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		if !in.captureMainModule(dir) {
			return false
		}
	}
	// A wildcard in go.work supersedes even a version-specific go.mod entry.
	for _, r := range file.Replace {
		if r.Old.Version == "" {
			maps.DeleteFunc(in.replacements, func(v, _ module.Version) bool { return v.Path == r.Old.Path })
		}
	}
	in.captureReplacements(root, file.Replace)
	return true
}

// configDigest distinguishes absent files from empty files. A replacement can
// change without affecting the length or timestamp of a module file.
func configDigest(path string) (string, bool) {
	digest, err := hashFileContent(path)
	return digest, err == nil || os.IsNotExist(err)
}

// selectionChanged checks for saves during discovery. Build tags can switch
// the selected files even when a tool restores their original timestamps.
func (in *discoveryInputs) selectionChanged(req goListRequest, start time.Time, before map[string]string) bool {
	changed := func(path string) bool {
		info, err := os.Stat(path)
		return err != nil || !info.ModTime().Before(start)
	}
	for path, digest := range in.Config {
		if digest != before[path] {
			return true
		}
	}
	for _, dir := range in.Dirs {
		if changed(dir.Path) {
			return true
		}
	}
	bc := build.Default
	bc.BuildTags = append([]string{"wireinject"}, strings.Fields(strings.ReplaceAll(req.Tags, ",", " "))...)
	env := req.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	// Go gives nonempty command environment settings precedence over go env -w.
	setting := func(key string) string {
		if value := envValue(env, key); value != "" {
			return value
		}
		return envValue(in.goenv, key)
	}
	if target := setting("GOOS"); target != "" {
		bc.GOOS = target
	}
	if arch := setting("GOARCH"); arch != "" {
		bc.GOARCH = arch
	}
	if cgo := setting("CGO_ENABLED"); cgo != "" {
		bc.CgoEnabled = cgo == "1"
	} else if bc.GOOS != runtime.GOOS || bc.GOARCH != runtime.GOARCH {
		bc.CgoEnabled = false
	}
	for _, f := range in.Files {
		if changed(f.Path) {
			return true
		}
		if !f.checkBuild {
			continue
		}
		bc.OpenFile = func(string) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(f.source)), nil
		}
		if match, err := bc.MatchFile(filepath.Split(f.Path)); err != nil || match != (f.Role != ignored) {
			return true
		}
	}
	return false
}

// validate reuses Go's package selection only when build inputs and package
// membership still agree with the listing that produced the cached bytes.
func (in *discoveryInputs) validate() cacheState {
	for path, resolved := range in.Links {
		if current, err := filepath.EvalSymlinks(path); err != nil || current != resolved {
			return rediscover
		}
	}
	for path, digest := range in.Config {
		if current, ok := configDigest(path); !ok || current != digest {
			return rediscover
		}
	}
	if len(in.Dirs) == 0 && len(in.Files) == 0 {
		return unchanged
	}
	return in.checkSources(true)
}

// markChanges remembers all edits since the last package selection. A second
// edit elsewhere must not resurrect an older declaration from the first file.
func (in *discoveryInputs) markChanges(meta map[string]*packageMeta) {
	dirs := make(map[string]bool)
	for _, file := range in.Files {
		if file.Changed {
			dirs[filepath.Dir(file.Path)] = true
		}
	}
	for _, m := range meta {
		m.sourceChanged = dirs[m.Dir]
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
		if !d.matchesImports(m) {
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
	if len(m.GoFiles) == 0 || len(m.ImportMap) != 0 || len(m.CgoFiles) != 0 {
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

// checkSources reads each file once. Static partitions bound open files
// without scheduling one goroutine per input in a large workspace.
func (in *discoveryInputs) checkSources(checkDirs bool) cacheState {
	workers := min(runtime.GOMAXPROCS(0), 8)
	states := make([]cacheState, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			if checkDirs {
				for i := w; i < len(in.Dirs); i += workers {
					if !matchesDiscoveryDir(&in.Dirs[i]) {
						return
					}
				}
			}
			state := unchanged
			for i := w; i < len(in.Files); i += workers {
				state = min(state, in.Files[i].check())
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
		case name == "go.mod", strings.HasSuffix(name, ".go") && (recursive || !strings.HasSuffix(name, "_test.go")):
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
