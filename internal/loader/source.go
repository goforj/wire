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
	"bytes"
	"fmt"
	"go/ast"
	"go/types"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"

	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"
)

// sourceOnly distinguishes generation from check and show, which can need
// compiler data for diagnostics and source locations.
func (r PackageLoadRequest) sourceOnly() bool {
	return r.FreshDiscovery || r.Discovery != nil && r.Discovery.sourceOnly
}

// hasExternalImports tells the diagnostic loader when a selection might have
// dropped packages referenced only in external function bodies.
func hasExternalImports(meta map[string]*packageMeta, workspace string) bool {
	for _, m := range meta {
		if !isLocalSourcePackage(workspace, m) {
			return true
		}
	}
	return false
}

// sourceGraph shares one type identity per import path. Only packages needed
// by local source or a retained declaration get scheduled.
type sourceGraph struct {
	loader *customTypedGraphLoader
	nodes  map[string]*sourcePackage
	slots  chan struct{}
	tasks  sync.WaitGroup
}

type sourcePackage struct {
	meta                           *packageMeta
	local, direct                  bool
	once                           sync.Once
	done                           chan struct{}
	pkg                            *packages.Package
	reusable                       bool
	err                            error
	declarations                   []byte
	read, parse, typecheck, encode time.Duration
}

// checkSourceGraph starts with ordinary Go source. If selection or type checking
// is incomplete, generation retries with the full loader for diagnostics.
func (l *customTypedGraphLoader) checkSourceGraph() error {
	if l.parseFile != nil {
		return unsupportedError{reason: "custom source parser"}
	}
	defer logTiming(l.ctx, "loader.declarations.source.wall", time.Now())
	g := sourceGraph{loader: l, nodes: make(map[string]*sourcePackage, len(l.meta)), slots: make(chan struct{}, min(runtime.GOMAXPROCS(0), 12))}
	l.source = make(map[string]bool)
	for path, m := range l.meta {
		if m == nil || m.Error != nil || m.ImportPath != path {
			return unsupportedError{reason: "incomplete package selection for " + path}
		}
		local := isLocalSourcePackage(l.workspace, m)
		if !local && !m.DepOnly {
			return unsupportedError{reason: "external injector target " + path}
		}
		if local {
			if !canCheckLocalSource(l.workspace, m) {
				return unsupportedError{reason: "incomplete local source for " + path}
			}
			l.source[path] = true
		}
		g.nodes[path] = &sourcePackage{meta: m, local: local, done: make(chan struct{})}
	}
	if err := g.validate(); err != nil {
		return err
	}
	for _, n := range g.nodes {
		if n.local || n.direct {
			g.schedule(n)
		}
	}
	g.tasks.Wait()
	// Publish only a complete graph. The diagnostic loader can still need
	// packages referenced exclusively from an omitted function body.
	for _, n := range g.nodes {
		if n.err != nil {
			return n.err
		}
	}
	var encode time.Duration
	for path, n := range g.nodes {
		encode += n.encode
		if n.pkg != nil {
			l.stats.recordSource(n)
		}
		if !n.local && !n.direct {
			delete(l.meta, path)
			continue
		}
		n.meta.Declarations = n.declarations
		l.packages[path] = n.pkg
		l.typesPkgs[path] = n.pkg.Types
		if n.reusable {
			l.reusable[path] = n.pkg.Types
		}
	}
	logInt(l.ctx, "loader.declarations.external", len(l.meta)-len(l.source))
	logInt(l.ctx, "loader.declarations.external.checked", l.stats.externalPackages)
	logDuration(l.ctx, "loader.declarations.encode.cumulative", encode)
	return nil
}

// recordSource combines per-package measurements after all concurrent work
// has stopped. Cumulative read and check times can exceed elapsed time.
func (s *typedLoadStats) recordSource(n *sourcePackage) {
	s.packages++
	s.filesRead += len(n.meta.GoFiles)
	s.read += n.read
	s.parse += n.parse
	s.typecheck += n.typecheck
	if n.local {
		s.localPackages++
		s.localFilesRead += len(n.meta.GoFiles)
		s.localRead += n.read
		s.localParse += n.parse
		s.localTypecheck += n.typecheck
	} else {
		s.externalPackages++
		s.externalFilesRead += len(n.meta.GoFiles)
		s.externalRead += n.read
		s.externalParse += n.parse
		s.externalTypecheck += n.typecheck
	}
}

// validate rejects cycles before a worker can wait for one of its importers.
// New imports that appear during parsing must be in this same graph.
func (g *sourceGraph) validate() error {
	seen := make(map[string]bool)
	var visit func(string) error
	visit = func(path string) error {
		if path == "unsafe" {
			return nil
		}
		if ready, ok := seen[path]; ok {
			if !ready {
				return fmt.Errorf("import cycle through %s", path)
			}
			return nil
		}
		n := g.nodes[path]
		if n == nil {
			return fmt.Errorf("missing package %s", path)
		}
		seen[path] = false
		for _, imp := range n.meta.Imports {
			if imp == "C" && len(n.meta.CgoFiles) > 0 {
				continue
			}
			if err := visit(imp); err != nil {
				return err
			}
			if dep := g.nodes[imp]; dep != nil && n.local && !dep.local && imp != "unsafe" {
				dep.direct = true
			}
		}
		seen[path] = true
		return nil
	}
	for path := range g.loader.source {
		if err := visit(path); err != nil {
			return err
		}
	}
	return nil
}

// schedule publishes the checked package to all importers by closing done.
// Waiting for an import never holds a parsing or checking slot.
func (g *sourceGraph) schedule(n *sourcePackage) {
	n.once.Do(func() {
		g.tasks.Go(func() {
			defer close(n.done)
			n.err = g.check(n)
		})
	})
}

// check waits to parse local bodies until their imports are ready. External
// declarations are smaller and determine which transitive imports are needed.
func (g *sourceGraph) check(n *sourcePackage) error {
	if err := g.loader.ctx.Err(); err != nil {
		return err
	}
	m := n.meta
	imports := m.Imports
	var files []*ast.File
	if !n.local {
		if len(m.GoFiles) == 0 || len(m.CgoFiles) > 0 || packageImportsWire(m) {
			return unsupportedError{reason: "native source or Wire provider set in " + m.ImportPath}
		}
		g.slots <- struct{}{}
		var err error
		files, imports, err = g.outline(n)
		<-g.slots
		if err != nil {
			return err
		}
	}
	for _, path := range imports {
		if path != "unsafe" {
			g.schedule(g.nodes[path])
		}
	}
	for _, path := range imports {
		if path == "unsafe" {
			continue
		}
		dep := g.nodes[path]
		<-dep.done
		if dep.err != nil {
			return dep.err
		}
	}
	g.slots <- struct{}{}
	defer func() { <-g.slots }()
	if err := g.loader.ctx.Err(); err != nil {
		return err
	}
	if n.local {
		return g.checkLocal(n)
	}
	return g.checkExternal(n, files)
}

// outline follows only imports still named by the exported API. A dependency
// referring back into the project needs the complete source graph.
func (g *sourceGraph) outline(n *sourcePackage) ([]*ast.File, []string, error) {
	m := n.meta
	files, err := g.loader.readDeclarations(n)
	if err != nil {
		return nil, nil, err
	}
	var imports []string
	for _, file := range files {
		for _, imp := range file.Imports {
			name, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return nil, nil, err
			}
			if name == "unsafe" {
				continue
			}
			path := resolvedImportTarget(m, name)
			dep := g.nodes[path]
			if dep == nil || dep.local || !slices.Contains(m.Imports, path) {
				return nil, nil, fmt.Errorf("unresolved import %s from %s", path, m.ImportPath)
			}
			imports = append(imports, path)
		}
	}
	return files, imports, nil
}

// checkLocal gives the existing source checker only its validated direct
// imports. Each worker owns its mutable tables and shares checked types.
func (g *sourceGraph) checkLocal(n *sourcePackage) error {
	m := n.meta
	w := *g.loader
	w.stats = typedLoadStats{}
	w.meta = map[string]*packageMeta{m.ImportPath: m}
	w.packages = make(map[string]*packages.Package, len(m.Imports)+1)
	w.typesPkgs = make(map[string]*types.Package, len(m.Imports)+1)
	w.isLocalCache = map[string]bool{m.ImportPath: true}
	w.loading = make(map[string]bool)
	if w.reusable != nil {
		w.reusable = make(map[string]*types.Package)
	}
	for _, path := range m.Imports {
		if path == "unsafe" {
			continue
		}
		dep := g.nodes[path]
		w.meta[path] = dep.meta
		w.packages[path] = dep.pkg
		w.typesPkgs[path] = dep.pkg.Types
		if dep.reusable {
			w.reusable[path] = dep.pkg.Types
		}
	}
	pkg, err := w.loadPackage(m.ImportPath)
	if err != nil {
		return err
	}
	n.pkg = pkg
	n.read, n.parse, n.typecheck = w.stats.read, w.stats.parse, w.stats.typecheck
	n.reusable = w.reusable[m.ImportPath] != nil
	return nil
}

// checkExternal keeps the methods and type identities needed for interface
// matching, aliases and generic instantiations, without generating machine code.
func (g *sourceGraph) checkExternal(n *sourcePackage, files []*ast.File) error {
	m := n.meta
	cfg := types.Config{
		Sizes:            types.SizesFor("gc", runtime.GOARCH),
		IgnoreFuncBodies: true,
		Importer: importerFunc(func(name string) (*types.Package, error) {
			if name == "unsafe" {
				return types.Unsafe, nil
			}
			dep := g.nodes[resolvedImportTarget(m, name)]
			if dep == nil || dep.pkg == nil {
				return nil, fmt.Errorf("missing import %s", name)
			}
			return dep.pkg.Types, nil
		}),
	}
	l := g.loader
	pkg := types.NewPackage(m.ImportPath, m.Name)
	start := time.Now()
	if err := l.checkFiles(m.ImportPath, types.NewChecker(&cfg, l.fset, pkg, nil), files); err != nil {
		return err
	}
	n.typecheck = time.Since(start)
	n.pkg = packageStub(l.fset, m)
	n.pkg.Types = pkg
	if !n.direct {
		return nil
	}
	if packageHasProviderSetVar(pkg) {
		return unsupportedError{reason: "external provider set in " + m.ImportPath}
	}
	if l.reusable != nil {
		var data bytes.Buffer
		start := time.Now()
		if err := gcexportdata.Write(&data, l.fset, pkg); err != nil {
			return err
		}
		n.declarations = data.Bytes()
		n.encode = time.Since(start)
	}
	return nil
}
