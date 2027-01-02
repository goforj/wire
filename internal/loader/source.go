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
	"go/scanner"
	"go/types"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"
)

// sourceGraph shares one type identity per import path. Only packages needed
// by local source or a retained declaration get scheduled.
type sourceGraph struct {
	loader *customTypedGraphLoader
	nodes  map[string]*sourcePackage
	slots  chan struct{}
	tasks  sync.WaitGroup
	native atomic.Bool
}

type sourcePackage struct {
	meta                           *packageMeta
	full, direct                   bool
	once                           sync.Once
	done                           chan struct{}
	pkg                            *packages.Package
	reusable                       bool
	err                            error
	declarations                   []byte
	read, parse, typecheck, encode time.Duration
}

// checkSourceGraph retains expressions for targets, local packages and every
// importer of a provider set. Other dependencies need only their declarations.
func (l *customTypedGraphLoader) checkSourceGraph() error {
	defer logTiming(l.ctx, "loader.declarations.source.wall", time.Now())
	g := sourceGraph{loader: l, nodes: make(map[string]*sourcePackage, len(l.meta)), slots: make(chan struct{}, min(runtime.GOMAXPROCS(0), 12))}
	source, err := sourcePackages(l.meta, l.workspace, l.requiredSource, nil)
	if err != nil {
		return err
	}
	l.source = source
	for path, m := range l.meta {
		if m.ImportPath != path {
			return unsupportedError{reason: "inconsistent package selection for " + path}
		}
		// Native bodies need cgo before any local package can be checked.
		if source[path] && m.needsGeneratedGo() {
			return errNative
		}
		g.nodes[path] = &sourcePackage{meta: m, full: source[path], done: make(chan struct{})}
	}
	if err := g.validate(); err != nil {
		return err
	}
	for _, n := range g.nodes {
		if n.full || n.direct {
			g.schedule(n)
		}
	}
	g.tasks.Wait()
	if g.native.Load() {
		return errNative
	}
	// Keep the original selection intact until all workers succeed.
	for _, n := range g.nodes {
		if n.err != nil {
			switch n.err.(type) {
			case scanner.ErrorList, types.Error:
				if hint := rebuildHint(l.discovery, l.activeGo); hint != "" {
					return fmt.Errorf("%w\n%s", n.err, hint)
				}
			}
			return n.err
		}
	}
	var encode time.Duration
	for path, n := range g.nodes {
		encode += n.encode
		if n.pkg != nil {
			l.stats.recordSource(n)
		}
		if !n.full && !n.direct {
			if n.meta.DepOnly {
				delete(l.meta, path)
			}
			continue
		}
		n.meta.Declarations = n.declarations
		l.packages[path] = n.pkg
		if n.pkg.Types != nil {
			l.typesPkgs[path] = n.pkg.Types
		}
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
	files := len(n.meta.GoFiles) + len(n.meta.CgoFiles)
	s.packages++
	s.filesRead += files
	s.read += n.read
	s.parse += n.parse
	s.typecheck += n.typecheck
	if n.full {
		s.localPackages++
		s.localFilesRead += files
		s.localRead += n.read
		s.localParse += n.parse
		s.localTypecheck += n.typecheck
	} else {
		s.externalPackages++
		s.externalFilesRead += files
		s.externalRead += n.read
		s.externalParse += n.parse
		s.externalTypecheck += n.typecheck
	}
}

// validate rejects cycles before a worker can wait for one of its importers.
// New imports that appear during parsing must be in this same graph.
func (g *sourceGraph) validate() error {
	seen := make(map[string]bool)
	var stack []string
	var visit func(string) error
	visit = func(path string) error {
		if path == "unsafe" {
			return nil
		}
		if ready, ok := seen[path]; ok {
			if !ready {
				return packages.Error{Pos: "-", Kind: packages.ListError,
					Msg: fmt.Sprintf("import cycle not allowed: import stack: %v", append(stack, path))}
			}
			return nil
		}
		n := g.nodes[path]
		if n == nil {
			return fmt.Errorf("missing package %s", path)
		}
		seen[path] = false
		stack = append(stack, path)
		for _, imp := range n.meta.Imports {
			if imp == "C" && n.meta.needsGeneratedGo() {
				continue
			}
			if err := visit(imp); err != nil {
				return err
			}
			if dep := g.nodes[imp]; dep != nil && n.full && !dep.full && imp != "unsafe" {
				dep.direct = true
			}
		}
		stack = stack[:len(stack)-1]
		seen[path] = true
		return nil
	}
	// Start at a requested package so errors include the complete import chain.
	for _, path := range nonDepRootImportPaths(g.loader.meta) {
		if err := visit(path); err != nil {
			return err
		}
	}
	// A selection may also contain disconnected source packages. Validate
	// these before scheduling them, even when no root imports them directly.
	for path := range g.loader.source {
		if !seen[path] {
			if err := visit(path); err != nil {
				return err
			}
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
			if n.err == errNative {
				g.native.Store(true)
			}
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
	// SWIG creates declarations that are absent from Go source. A dependency
	// using cgo may need C only inside function bodies that we can omit.
	if len(m.SwigFiles)+len(m.SwigCXXFiles) > 0 {
		return errNative
	}
	if len(m.GoFiles)+len(m.CgoFiles) == 0 {
		if m.Error == nil {
			return fmt.Errorf("no readable source for %s", m.ImportPath)
		}
		n.pkg = packageStub(g.loader.fset, m)
		appendPackageMetaError(n.pkg, m)
		return nil
	}
	if m.Error != nil && !n.full {
		return fmt.Errorf("%s: %s", m.ImportPath, m.Error.Err)
	}
	imports := m.Imports
	var files []*ast.File
	if !n.full {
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
	if g.native.Load() {
		return errNative
	}
	if n.full {
		return g.checkFull(n)
	}
	return g.checkExternal(n, files)
}

// outline follows only imports still named by the exported API. A dependency
// referring back into the project needs the complete source graph.
func (g *sourceGraph) outline(n *sourcePackage) ([]*ast.File, []string, error) {
	// Another worker can discover a C type while this package waits for
	// a slot. The compiled selection will replace the entire graph.
	if g.native.Load() {
		return nil, nil, errNative
	}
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
			if name == "C" {
				return nil, nil, errNative
			}
			path := resolvedImportTarget(m, name)
			dep := g.nodes[path]
			if dep == nil || dep.full || !slices.Contains(m.Imports, path) {
				return nil, nil, fmt.Errorf("unresolved import %s from %s", path, m.ImportPath)
			}
			imports = append(imports, path)
		}
	}
	return files, imports, nil
}

// checkFull keeps all provider expressions and shares checked import types.
// Each worker owns its mutable tables.
func (g *sourceGraph) checkFull(n *sourcePackage) error {
	m := n.meta
	w := *g.loader
	w.stats = typedLoadStats{}
	w.meta = map[string]*packageMeta{m.ImportPath: m}
	w.packages = make(map[string]*packages.Package, len(m.Imports)+1)
	w.typesPkgs = make(map[string]*types.Package, len(m.Imports)+1)
	w.isLocalCache = make(map[string]bool)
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
		Sizes:            g.loader.sizes,
		GoVersion:        m.Module.languageVersion(),
		IgnoreFuncBodies: true,
		Importer: importerFunc(func(name string) (*types.Package, error) {
			if name == "unsafe" {
				return types.Unsafe, nil
			}
			dep := g.nodes[resolvedImportTarget(m, name)]
			if dep == nil || dep.pkg == nil || dep.pkg.Types == nil {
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
