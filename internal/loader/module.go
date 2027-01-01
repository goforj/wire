// Copyright 2026 The Wire Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package loader

import (
	"context"
	"fmt"
	"go/build"
	"go/version"
	"io/fs"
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

// startupExperiments tracks the environment go/build used to initialize
// ToolTags. A caller may change the process environment before invoking Wire.
var startupExperiments = os.Getenv("GOEXPERIMENT")

type moduleGraph struct {
	manifest    *modfile.File
	moduleCache string
	main        *goListModule
	nested      []string
	build       build.Context
	packages    map[string]*packageMeta
	pending     []*packageMeta
	external    map[string]bool
}

// listModule checks local and downloaded sources in one module when selection is unambiguous.
func listModule(ctx context.Context, req goListRequest) (*moduleGraph, error) {
	start := time.Now()
	graph, err := newModuleGraph(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := graph.targets(req); err != nil {
		return nil, err
	}
	if err := graph.walk(ctx); err != nil {
		return nil, err
	}
	logTiming(ctx, "loader.discovery.module.wall", start)
	logInt(ctx, "loader.discovery.module.packages", len(graph.packages))
	logInt(ctx, "loader.discovery.external.imports", len(graph.external))
	// Go resolves replacements and exclusions. Keep the local graph intact
	// if a missing download or ambiguous import requires Go's selection.
	if req.sourceOnly && len(graph.manifest.Replace) == 0 && len(graph.manifest.Exclude) == 0 && len(graph.external) > 0 {
		projected := *graph
		projected.packages = maps.Clone(graph.packages)
		if err := projected.loadDependencies(ctx); err == nil {
			return &projected, nil
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		} else {
			debugf(ctx, "loader.discovery.metadata=%q", err)
		}
	}
	if len(graph.external) > 0 {
		req.Patterns = slices.Sorted(maps.Keys(graph.external))
		// Only exact dependency queries can use the index. Local roots were
		// selected above, and we check mutable replacements below.
		list := goList
		if req.sourceOnly {
			list = queryGoList
		}
		deps, err := list(ctx, req)
		if err != nil {
			return nil, err
		}
		for path, m := range deps {
			if m.Error != nil || m.Module != nil && m.Module.Main || graph.packages[path] != nil || !m.DepOnly && m.Name == "main" {
				return nil, fmt.Errorf("external import requires Go resolution: %s", path)
			}
			if req.sourceOnly && localSourceModule(m.Module) != nil && !graph.matchesReplacement(m) {
				return nil, fmt.Errorf("local dependency %s requires fresh selection", path)
			}
			m.DepOnly = true
			graph.packages[path] = m
			delete(graph.external, path)
		}
		if len(graph.external) > 0 {
			return nil, fmt.Errorf("unresolved external imports")
		}
	}
	return graph, nil
}

// matchesReplacement checks local source independently of Go's directory
// index. A preserved timestamp can hide a change to the entire import graph.
func (g *moduleGraph) matchesReplacement(m *packageMeta) bool {
	if len(m.ImportMap) != 0 || m.needsGeneratedGo() {
		return false
	}
	fresh := &packageMeta{ImportPath: m.ImportPath, Dir: m.Dir, Module: m.Module}
	return g.dependencyFiles(fresh) == nil && !fresh.needsGeneratedGo() &&
		fresh.Name == m.Name && slices.Equal(fresh.GoFiles, m.GoFiles) &&
		slices.Equal(fresh.Imports, m.Imports)
}

// newModuleGraph asks for the effective toolchain and build settings once.
// A different toolchain can select different release and experiment tags.
func newModuleGraph(ctx context.Context, req goListRequest) (*moduleGraph, error) {
	if filepath.IsAbs(envValue(req.Env, "GOWORK")) {
		return nil, fmt.Errorf("explicit workspace")
	}
	env := req.active
	if env.digest == "" {
		var err error
		env, err = queryGoEnv(ctx, req, false)
		if err != nil {
			return nil, err
		}
	}
	if env.GOMOD == "" || env.GOMOD == os.DevNull || env.GOWORK != "" && env.GOWORK != "off" {
		return nil, fmt.Errorf("outside a single module")
	}
	if env.GOVERSION != runtime.Version() || env.GOOS != runtime.GOOS || env.GOARCH != runtime.GOARCH || env.GOEXPERIMENT != "" {
		return nil, fmt.Errorf("non-native build")
	}
	// Go checks compiler command quoting and relative paths even when
	// the selected package contains no native files.
	for _, compiler := range []string{env.CC, env.CXX, env.FC} {
		relative := compiler != "" && !filepath.IsAbs(compiler) && filepath.Base(compiler) != compiler
		if relative || strings.ContainsAny(compiler, "'\"") {
			return nil, fmt.Errorf("compiler command needs Go validation")
		}
	}
	// ToolTags are fixed at startup. Changing GOARCH on a copied context
	// would still select the original architecture's feature files.
	bc := build.Default
	if bc.GOOS != env.GOOS || bc.GOARCH != env.GOARCH || startupExperiments != env.GOEXPERIMENT {
		return nil, fmt.Errorf("different startup build tags")
	}
	if env.GOAMD64 != "" && env.GOAMD64 != "v1" || env.GOARM64 != "" && env.GOARM64 != "v8.0" ||
		slices.Contains(bc.ToolTags, "amd64.v2") || slices.Contains(bc.ToolTags, "arm64.v8.1") {
		return nil, fmt.Errorf("custom architecture tags")
	}
	for _, opt := range strings.Fields(env.GOFLAGS) {
		if value, ok := strings.CutPrefix(opt, "-p="); ok {
			if n, err := strconv.Atoi(value); err != nil || n < 1 || strconv.Itoa(n) != value {
				return nil, fmt.Errorf("invalid build parallelism")
			}
		} else if opt != "-mod=mod" && opt != "-mod=readonly" {
			return nil, fmt.Errorf("custom build flags")
		}
	}
	root := canonicalLoaderPath(filepath.Dir(env.GOMOD))
	if _, err := os.Stat(filepath.Join(root, "vendor")); !os.IsNotExist(err) {
		return nil, fmt.Errorf("vendor directory")
	}
	data, err := os.ReadFile(env.GOMOD)
	if err != nil {
		return nil, err
	}
	file, err := modfile.Parse(env.GOMOD, data, nil)
	if err != nil || file.Module == nil || !localModulePath(file.Module.Mod.Path, env.GOROOT) {
		return nil, fmt.Errorf("unrecognized module")
	}
	if file.Go != nil && version.Compare("go"+file.Go.Version, env.GOVERSION) > 0 {
		return nil, fmt.Errorf("module requires a newer toolchain")
	}
	// Before module graph pruning, an indirect requirement can compete
	// with a local package without appearing in the main go.mod.
	if len(file.Require) > 0 && (file.Go == nil || version.Compare("go"+file.Go.Version, "go1.17") < 0) {
		return nil, fmt.Errorf("unpruned module graph")
	}
	if len(file.Ignore) != 0 {
		return nil, fmt.Errorf("module ignore directives")
	}
	path := file.Module.Mod.Path
	var nested []string
	for _, dep := range file.Require {
		if hasModulePrefix(path, dep.Mod.Path) {
			return nil, fmt.Errorf("overlapping module roots for %s", path)
		}
		if strings.HasPrefix(dep.Mod.Path, path+"/") {
			nested = append(nested, dep.Mod.Path)
		}
	}
	if strings.ContainsAny(req.Tags, "\"'") {
		return nil, fmt.Errorf("complex build tags")
	}
	bc.GOROOT = canonicalLoaderPath(env.GOROOT)
	bc.CgoEnabled = env.CGO_ENABLED == "1"
	tags := wireBuildTags(req.Tags)
	if strings.Contains(tags, " ") {
		bc.BuildTags = strings.FieldsFunc(tags, func(r rune) bool {
			return strings.ContainsRune(goFlagSpace, r)
		})
	} else {
		bc.BuildTags = strings.Split(tags, ",")
	}
	return &moduleGraph{manifest: file, moduleCache: env.GOMODCACHE,
		main:     mainModule(root, file),
		nested:   nested,
		build:    bc,
		packages: make(map[string]*packageMeta),
		external: make(map[string]bool),
	}, nil
}

// localModulePath allows a main module such as "backend" without requiring
// a download domain. Leave special names and possible standard-library
// collisions to Go, including a module such as "net" that imports "net/url".
func localModulePath(path, goroot string) bool {
	if module.CheckPath(path) == nil {
		return true
	}
	first, _, _ := strings.Cut(path, "/")
	if goroot == "" || strings.Contains(first, ".") || module.CheckImportPath(path) != nil {
		return false
	}
	switch first {
	case "C", "all", "cmd", "go", "main", "std", "toolchain", "unsafe":
		return false
	}
	_, err := os.Stat(filepath.Join(goroot, "src", first))
	return os.IsNotExist(err)
}

// mainModule gives source discovery and cache validation the same module
// identity as go list, including the language version used for selection.
func mainModule(dir string, file *modfile.File) *goListModule {
	m := &goListModule{Path: file.Module.Mod.Path, Dir: dir, Main: true, GoMod: filepath.Join(dir, "go.mod")}
	if file.Go != nil {
		m.GoVersion = file.Go.Version
	}
	return m
}

// targets expands local directory patterns only. Go owns named files,
// partial wildcards, and patterns that cross module boundaries.
func (g *moduleGraph) targets(req goListRequest) error {
	for _, pattern := range req.Patterns {
		if pattern != "." && !strings.HasPrefix(pattern, "./") {
			return fmt.Errorf("non-directory pattern")
		}
		pattern, wildcard := strings.CutSuffix(pattern, "/...")
		if strings.Contains(pattern, "...") || strings.HasSuffix(pattern, ".go") {
			return fmt.Errorf("complex package pattern")
		}
		dir := filepath.Join(canonicalLoaderPath(req.WD), pattern)
		if !isWorkspacePackage(g.main.Dir, dir) {
			return fmt.Errorf("outside module")
		}
		if !wildcard {
			if err := g.target(dir); err != nil {
				return err
			}
			continue
		}
		// WalkDir can skip an entire subtree without visiting a package.
		// Check this explicit root even if another pattern already matched.
		if err := g.checkLocalDir(dir); err != nil {
			return err
		}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := d.Name()
			// Go walks the working directory for ./... even inside testdata,
			// but ./testdata/... applies the normal directory exclusions.
			if path == dir && filepath.Clean(pattern) == "." {
				return nil
			}
			if d.IsDir() {
				if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
					return filepath.SkipDir
				}
				// A package named vendor can itself match a wildcard, even
				// though vendored packages below it generally do not.
				if name == "vendor" {
					return fmt.Errorf("wildcard includes a vendor directory")
				}
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
					return filepath.SkipDir
				} else if !os.IsNotExist(err) {
					return err
				}
			} else if strings.HasSuffix(name, ".go") && !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_") {
				return g.target(filepath.Dir(path))
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if len(g.pending) == 0 {
		return fmt.Errorf("no local packages")
	}
	return nil
}

// target records all roots before following imports so wildcard siblings
// keep their own result slots even when one imports another.
func (g *moduleGraph) target(dir string) error {
	rel, err := filepath.Rel(g.main.Dir, dir)
	if err != nil {
		return err
	}
	path := g.main.Path
	if rel != "." {
		path += "/" + filepath.ToSlash(rel)
	}
	return g.add(path, false)
}

// add queues each local package once. External imports can be resolved
// together once all the local files have been selected.
func (g *moduleGraph) add(path string, dep bool) error {
	if g.packages[path] != nil || g.external[path] {
		return nil
	}
	if module.CheckImportPath(path) != nil || strings.Contains(path, "...") || path == "all" || path == "std" || path == "cmd" {
		return fmt.Errorf("unsupported import %q", path)
	}
	if !g.local(path) {
		if !dep {
			return fmt.Errorf("target in another module: %s", path)
		}
		g.external[path] = true
		return nil
	}
	dir := filepath.Join(g.main.Dir, filepath.FromSlash(strings.TrimPrefix(path, g.main.Path)))
	m := &packageMeta{ImportPath: path, Dir: dir, Module: g.main, DepOnly: dep}
	g.packages[path] = m
	g.pending = append(g.pending, m)
	return nil
}

// hasModulePrefix compares complete import path components so app and apple stay distinct.
func hasModulePrefix(path, mod string) bool {
	return path == mod || strings.HasPrefix(path, mod+"/")
}

// local leaves submodules to Go, even when their import paths share the
// main module's prefix. Go can detect ambiguous imports and replacements.
func (g *moduleGraph) local(path string) bool {
	if !hasModulePrefix(path, g.main.Path) {
		return false
	}
	for _, mod := range g.nested {
		if hasModulePrefix(path, mod) {
			return false
		}
	}
	return true
}

// walk discovers packages in batches. Only the calling goroutine mutates
// the graph between levels of the import tree.
func (g *moduleGraph) walk(ctx context.Context) error {
	return g.walkImports(ctx, g.selectFiles, func(path string) error { return g.add(path, true) })
}

// walkImports uses the same directory walk for project and dependency sources.
func (g *moduleGraph) walkImports(ctx context.Context, selectFiles func(*packageMeta) error, add func(string) error) error {
	for len(g.pending) > 0 {
		batch := g.pending
		g.pending = nil
		if err := scanPackages(ctx, batch, selectFiles); err != nil {
			return err
		}
		for _, m := range batch {
			for _, imp := range m.Imports {
				if err := add(imp); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// scanPackages bounds concurrent filesystem work for both discovery and
// verification. Workers only read the graph until the whole batch finishes.
func scanPackages(ctx context.Context, batch []*packageMeta, scan func(*packageMeta) error) error {
	n := min(len(batch), runtime.GOMAXPROCS(0), 8)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			for j := i; j < len(batch); j += n {
				if err := ctx.Err(); err != nil {
					errs[i] = err
					return
				}
				if err := scan(batch[j]); err != nil {
					errs[i] = err
					return
				}
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// checkLocalDir leaves symlinks and nested modules to Go, including paths
// whose final directory contains no Go files.
func (g *moduleGraph) checkLocalDir(dir string) error {
	for ; dir != g.main.Dir; dir = filepath.Dir(dir) {
		if dir == filepath.Dir(dir) {
			return fmt.Errorf("directory outside module: %s", dir)
		}
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return fmt.Errorf("unresolved package directory: %s", dir)
		}
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); !os.IsNotExist(err) {
			return fmt.Errorf("nested module at %s", dir)
		}
	}
	return nil
}

// selectFiles uses Go's build constraints and filename rules. Native packages
// need extra information from the Go command.
func (g *moduleGraph) selectFiles(m *packageMeta) error {
	if err := g.checkLocalDir(m.Dir); err != nil {
		return err
	}
	pkg, err := g.build.ImportDir(m.Dir, 0)
	if err != nil {
		return err
	}
	if len(pkg.CgoFiles)+len(pkg.SwigFiles)+len(pkg.SwigCXXFiles) > 0 || pkg.Name == "main" && m.DepOnly {
		return fmt.Errorf("unsupported local package %s", m.ImportPath)
	}
	for _, imp := range pkg.Imports {
		if i := strings.LastIndex("/"+imp+"/", "/internal/"); i >= 0 && (i == 0 || !strings.HasPrefix(m.ImportPath+"/", imp[:i])) {
			return fmt.Errorf("restricted internal import: %s", imp)
		}
		if strings.Contains("/"+imp, "/vendor/") {
			return fmt.Errorf("vendored import: %s", imp)
		}
	}
	m.Name, m.Imports = pkg.Name, pkg.Imports
	for _, name := range pkg.GoFiles {
		m.GoFiles = append(m.GoFiles, filepath.Join(m.Dir, name))
	}
	return nil
}
