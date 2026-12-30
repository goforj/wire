package loader

import (
	"crypto/sha256"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"golang.org/x/mod/modfile"
)

// The strongest invalidation wins across all inputs in the request.
type cacheState int

const (
	rediscover cacheState = iota
	regenerate
	refresh
	unchanged
)

type discoveryInputs struct {
	Config map[string]string
	Dirs   []discoveryDirMeta
	Files  []sourceInput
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
	Path                          string
	Role                          sourceRole
	Changed                       bool
	Content, Header, Declarations string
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
		if m.DepOnly && !isLocalSourcePackage(root, m) {
			continue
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
				in.Files = append(in.Files, sourceInput{Path: path, Role: files[path]})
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
	if work != "off" && !captureWorkspace(config, work) {
		return false
	}
	for path := range config {
		digest, ok := configDigest(path)
		if !ok {
			return false
		}
		config[path] = digest
	}
	in.Config = config
	return true
}

// captureWorkspace includes modules outside the import graph because their
// requirements and replacements can change which version Go selects.
func captureWorkspace(config map[string]string, work string) bool {
	config[work] = ""
	data, err := os.ReadFile(work)
	if err != nil {
		return os.IsNotExist(err)
	}
	file, err := modfile.ParseWork(work, data, nil)
	if err != nil {
		return false
	}
	root := filepath.Dir(work)
	config[work+".sum"] = ""
	config[filepath.Join(root, "vendor", "modules.txt")] = ""
	for _, use := range file.Use {
		dir := use.Path
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		config[filepath.Join(dir, "go.mod")] = ""
		config[filepath.Join(dir, "go.sum")] = ""
	}
	return true
}

// configDigest distinguishes absent files from empty files. A replacement can
// change without affecting the length or timestamp of a module file.
func configDigest(path string) (string, bool) {
	digest, err := hashFileContent(path)
	return digest, err == nil || os.IsNotExist(err)
}

// validate reuses Go's package selection only when build inputs and package
// membership still agree with the listing that produced the cached bytes.
func (in *discoveryInputs) validate() cacheState {
	for path, digest := range in.Config {
		if current, ok := configDigest(path); !ok || current != digest {
			return rediscover
		}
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
		return unchanged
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
	header, decls := content, string(content[:])
	if err == nil {
		positions := fs.File(file.Pos())
		end := file.Name.End()
		if n := len(file.Imports); n > 0 {
			end = file.Imports[n-1].End()
		}
		if f.Role == ignored {
			end = file.Package
		}
		header = sha256.Sum256(src[:positions.Offset(end)])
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
	f.Header, f.Content, f.Declarations = string(header[:]), string(content[:]), decls
	return state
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
