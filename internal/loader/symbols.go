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
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/tools/go/packages"
)

// symbolFile keeps the source positions and file-local aliases of selected declarations.
type symbolFile struct {
	file  *ast.File
	names map[string]string
	used  map[string]bool
	keep  map[ast.Decl]bool
	path  string
}

// declaration binds a selectable name to its source.
type declaration struct {
	file *symbolFile
	node ast.Decl
}

// symbolPackage represents one package in a single generation.
type symbolPackage struct {
	meta    *packageMeta
	names   map[string]declaration
	methods map[string][]declaration
	files   []*symbolFile
}

// declarationGraph tracks only the names reachable from injector declarations.
type declarationGraph struct {
	req     PackageLoadRequest
	root    string
	mod     string
	build   build.Context
	cfg     *modfile.File
	pkgs    map[string]*symbolPackage
	pending map[string]map[string]bool
	methods map[string]bool
	broad   bool
}

// InjectorDeclarations preserves package names even when their definitions were pruned.
type InjectorDeclarations struct {
	Packages []*packages.Package
	Reserved map[string]map[string]bool
}

// LoadInjectorDeclarations loads signatures and provider expressions for generation.
// Callers retry with the normal loader when a declaration needs more context.
func LoadInjectorDeclarations(ctx context.Context, r PackageLoadRequest) (*InjectorDeclarations, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.Fset == nil {
		r.Fset = token.NewFileSet()
	}
	r.WD = canonicalLoaderPath(r.WD)
	root := detectModuleRoot(r.WD)
	if !declarationBuildSupported(root, r.Env) {
		return nil, unsupportedError{reason: "requires Go build configuration"}
	}
	src, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return nil, err
	}
	cfg, err := modfile.Parse("go.mod", src, nil)
	if err != nil {
		return nil, err
	}
	if cfg.Module == nil {
		return nil, unsupportedError{reason: "missing module path"}
	}
	g := &declarationGraph{req: r, root: root, mod: cfg.Module.Mod.Path, cfg: cfg, build: build.Default,
		pkgs: map[string]*symbolPackage{}, pending: map[string]map[string]bool{}, methods: map[string]bool{}}
	g.build.BuildTags = append([]string{"wireinject"}, strings.Fields(strings.ReplaceAll(r.Tags, ",", " "))...)
	if err := g.targets(ctx); err != nil {
		return nil, err
	}
	if err := g.resolve(ctx); err != nil {
		return nil, err
	}
	meta, err := g.materialize()
	if err != nil {
		return nil, err
	}
	roots := nonDepRootImportPaths(meta)
	targets := make(map[string]struct{}, len(roots))
	for _, path := range roots {
		targets[path] = struct{}{}
	}
	pkgs, err := loadCustomPackagesFromMeta(ctx, r.WD, r.Env, r.Fset, meta, targets, roots, nil, time.Since(start), "declarations")
	if err != nil {
		return nil, err
	}
	reserved := make(map[string]map[string]bool, len(roots))
	for _, path := range roots {
		reserved[path] = make(map[string]bool)
		for name := range g.pkgs[path].names {
			reserved[path][name] = true
		}
	}
	return &InjectorDeclarations{Packages: pkgs, Reserved: reserved}, nil
}

// declarationBuildSupported leaves workspace and nonstandard file selection to Go.
func declarationBuildSupported(root string, env []string) bool {
	cgo := "0"
	if build.Default.CgoEnabled {
		cgo = "1"
	}
	for key, want := range map[string]string{
		"GOOS": build.Default.GOOS, "GOARCH": build.Default.GOARCH,
		"CGO_ENABLED": cgo, "GO111MODULE": "on",
	} {
		if v := envValue(env, key); v != "" && v != want {
			return false
		}
	}
	for _, flag := range strings.Fields(envValue(env, "GOFLAGS")) {
		if !strings.HasPrefix(flag, "-p=") {
			return false
		}
	}
	if work := envValue(env, "GOWORK"); work != "" {
		return work == "off"
	}
	for dir := root; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "go.work")); !os.IsNotExist(err) {
			return false
		}
		if filepath.Dir(dir) == dir {
			return true
		}
	}
}

// request queues each name in the package that owns its declaration.
func (g *declarationGraph) request(path, name string) {
	if g.pending[path] == nil {
		g.pending[path] = map[string]bool{}
	}
	g.pending[path][name] = true
}

// index records available declarations before following references across files.
func (g *declarationGraph) index(m *packageMeta, primary bool) error {
	p := &symbolPackage{meta: m, names: map[string]declaration{}, methods: map[string][]declaration{}}
	g.pkgs[m.ImportPath] = p
	for _, filename := range m.GoFiles {
		f, err := parser.ParseFile(g.req.Fset, filename, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		if m.Name != "" && m.Name != f.Name.Name {
			return unsupportedError{reason: "mixed packages"}
		}
		m.Name = f.Name.Name
		file := &symbolFile{file: f, names: map[string]string{}, used: map[string]bool{}, keep: map[ast.Decl]bool{}, path: filename}
		p.files = append(p.files, file)
		for _, im := range f.Imports {
			path, err := strconv.Unquote(im.Path.Value)
			if err != nil || module.CheckImportPath(path) != nil {
				return unsupportedError{reason: "invalid import path"}
			}
			name := filepath.Base(path)
			if _, err := strconv.Atoi(strings.TrimPrefix(name, "v")); strings.HasPrefix(name, "v") && err == nil {
				name = filepath.Base(filepath.Dir(path))
			}
			if im.Name != nil {
				name = im.Name.Name
			}
			if path == "C" || name == "." {
				return unsupportedError{reason: "requires full imports"}
			}
			file.names[name] = path
			if primary && name == "_" {
				g.broad = true
			}
		}
		inject := false
		if primary {
			ast.Inspect(f, func(n ast.Node) bool {
				if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == "Build" {
					if id, ok := s.X.(*ast.Ident); ok && isWireImportPath(file.names[id.Name]) {
						inject = true
					}
				}
				return !inject
			})
		}
		for _, d := range f.Decls {
			ref := declaration{file, d}
			if fn, ok := d.(*ast.FuncDecl); ok {
				if !inject {
					fn.Body = nil
				}
				if inject && (fn.Recv != nil || fn.Name.Name == "init") {
					return unsupportedError{reason: "injector file has additional declarations"}
				}
				if fn.Recv != nil {
					p.methods[fn.Name.Name] = append(p.methods[fn.Name.Name], ref)
					continue
				}
				if fn.Name.Name == "init" {
					continue
				}
			}
			for _, name := range declarationNames(d, !inject) {
				if name == "_" {
					if inject {
						return unsupportedError{reason: "blank declaration"}
					}
					continue
				}
				if _, ok := p.names[name]; ok {
					return unsupportedError{reason: "duplicate package declaration"}
				}
				p.names[name] = ref
				if inject {
					g.request(m.ImportPath, name)
				}
			}
		}
	}
	return nil
}

// declarationNames indexes package symbols and trims opaque named structs outside injector files.
func declarationNames(d ast.Decl, opaque bool) []string {
	var names []string
	switch v := d.(type) {
	case *ast.FuncDecl:
		if v.Recv == nil {
			return []string{v.Name.Name}
		}
	case *ast.GenDecl:
		for _, sp := range v.Specs {
			switch spec := sp.(type) {
			case *ast.TypeSpec:
				// Field-based providers and nonempty literals use the full loader.
				if st, ok := spec.Type.(*ast.StructType); ok && opaque && !spec.Assign.IsValid() {
					st.Fields.List = nil
				}
				names = append(names, spec.Name.Name)
			case *ast.ValueSpec:
				for _, id := range spec.Names {
					names = append(names, id.Name)
				}
			}
		}
	}
	return names
}

// local applies build constraints before indexing a module package.
func (g *declarationGraph) local(path string, primary bool) error {
	dir := filepath.Join(g.root, strings.TrimPrefix(path, g.mod))
	if !filepath.IsLocal(strings.TrimPrefix(path, g.mod+"/")) && path != g.mod {
		return unsupportedError{reason: "nonlocal path"}
	}
	if detectModuleRoot(dir) != g.root {
		return unsupportedError{reason: "nested module"}
	}
	es, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	m := &packageMeta{ImportPath: path, Dir: dir, DepOnly: !primary, Module: &goListModule{Path: g.mod, Main: true, Dir: g.root, GoMod: filepath.Join(g.root, "go.mod")}}
	for _, en := range es {
		name := en.Name()
		if en.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if !en.Type().IsRegular() {
			return unsupportedError{reason: "nonregular source"}
		}
		ok, e := g.build.MatchFile(dir, name)
		if e != nil {
			return e
		}
		if ok {
			m.GoFiles = append(m.GoFiles, filepath.Join(dir, name))
		}
	}
	return g.index(m, primary)
}

// targets expands module-relative package patterns without traversing dependencies.
func (g *declarationGraph) targets(ctx context.Context) error {
	for _, pat := range g.req.Patterns {
		var dir string
		switch {
		case pat == g.mod || strings.HasPrefix(pat, g.mod+"/"):
			dir = filepath.Join(g.root, strings.TrimPrefix(pat, g.mod))
		case pat == "." || strings.HasPrefix(pat, "./"):
			dir = filepath.Join(g.req.WD, pat)
		default:
			return unsupportedError{reason: "nonlocal pattern"}
		}
		dirs := []string{dir}
		if strings.Contains(pat, "...") {
			if !strings.HasSuffix(pat, "/...") || strings.Count(pat, "...") != 1 {
				return unsupportedError{reason: "partial wildcard"}
			}
			var err error
			if detectModuleRoot(filepath.Dir(dir)) != g.root {
				return unsupportedError{reason: "outside module"}
			}
			dirs, err = findInjectors(ctx, filepath.Dir(dir))
			if err != nil {
				return err
			}
		}
		for _, d := range dirs {
			rel, err := filepath.Rel(g.root, d)
			if err != nil || !filepath.IsLocal(rel) {
				return unsupportedError{reason: "outside module"}
			}
			if err := g.local(filepath.ToSlash(filepath.Join(g.mod, rel)), true); err != nil {
				return err
			}
		}
	}
	return nil
}

// follow retains the imports and declarations used by a provider or injector.
func (g *declarationGraph) follow(p *symbolPackage, d declaration) {
	if d.node == nil || d.file.keep[d.node] {
		return
	}
	d.file.keep[d.node] = true
	ast.Inspect(d.node, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			// Legacy struct providers require the field list.
			for _, arg := range x.Args {
				if _, ok := ast.Unparen(arg).(*ast.CompositeLit); ok {
					sel, ok := x.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Value" {
						g.broad = true
					}
				}
			}
		case *ast.CompositeLit:
			if len(x.Elts) > 0 {
				g.broad = true
			}
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			if !ok || d.file.names[id.Name] == "" {
				g.broad = true
				return false
			}
			if x.Sel.Name == "FieldsOf" || x.Sel.Name == "Struct" || x.Sel.Name == "InterfaceValue" {
				g.broad = true
			}
			path := d.file.names[id.Name]
			// Layout constants in signatures depend on fields omitted from opaque structs.
			if path == "unsafe" {
				switch x.Sel.Name {
				case "Sizeof", "Alignof", "Offsetof":
					g.broad = true
					return false
				}
			}
			d.file.used[path] = true
			g.request(path, x.Sel.Name)
			return false
		case *ast.Ident:
			if _, ok := p.names[x.Name]; ok {
				g.request(p.meta.ImportPath, x.Name)
			}
		case *ast.InterfaceType:
			for _, m := range x.Methods.List {
				for _, id := range m.Names {
					g.methods[id.Name] = true
				}
			}
		}
		return true
	})
}

// resolve follows signatures to a fixed point before looking up external packages in batches.
func (g *declarationGraph) resolve(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		progress := false
		external := []string{}
		for path, ids := range g.pending {
			p := g.pkgs[path]
			if p == nil {
				if path == g.mod || strings.HasPrefix(path, g.mod+"/") {
					if e := g.local(path, false); e != nil {
						return e
					}
					p = g.pkgs[path]
				} else {
					external = append(external, path)
					continue
				}
			}
			for id := range ids {
				delete(ids, id)
				if d := p.names[id]; d.node != nil && !d.file.keep[d.node] {
					g.follow(p, d)
					progress = true
				}
			}
		}
		for _, p := range g.pkgs {
			for name := range g.methods {
				for _, d := range p.methods[name] {
					list := d.node.(*ast.FuncDecl).Recv.List
					if len(list) != 1 {
						return unsupportedError{reason: "invalid receiver"}
					}
					recv := list[0].Type
					if ptr, ok := recv.(*ast.StarExpr); ok {
						recv = ptr.X
					}
					if id, ok := recv.(*ast.Ident); ok {
						owner := p.names[id.Name]
						if owner.file == nil || !owner.file.keep[owner.node] {
							continue
						}
					}
					if !d.file.keep[d.node] {
						g.follow(p, d)
						progress = true
					}
				}
			}
		}
		if g.broad {
			return unsupportedError{reason: "requires full declaration analysis"}
		}
		if progress {
			continue
		}
		if len(external) == 0 {
			break
		}
		if err := g.external(ctx, external); err != nil {
			return err
		}
	}
	return nil
}

// external locates dependency sources without requesting export data or transitive imports.
func (g *declarationGraph) external(ctx context.Context, external []string) error {
	var unresolved []string
	for _, path := range external {
		dir := ""
		for _, rep := range g.cfg.Replace {
			if isWireImportPath(path) && rep.Old.Version == "" && rep.Old.Path == path && rep.New.Version == "" {
				dir = rep.New.Path
				if !filepath.IsAbs(dir) {
					dir = filepath.Join(g.root, dir)
				}
			}
		}
		if dir == "" {
			unresolved = append(unresolved, path)
			continue
		}
		pkg, e := g.build.ImportDir(dir, 0)
		if e != nil {
			return e
		}
		if len(pkg.CgoFiles) > 0 {
			return unsupportedError{reason: "cgo dependency"}
		}
		m := &packageMeta{ImportPath: path, Dir: dir, Name: pkg.Name, DepOnly: true}
		for _, name := range pkg.GoFiles {
			m.GoFiles = append(m.GoFiles, filepath.Join(dir, name))
		}
		if e := g.index(m, false); e != nil {
			return e
		}
	}
	if len(unresolved) == 0 {
		return nil
	}
	sort.Strings(unresolved)
	args := append([]string{"list", "-find", "-json=Name,Dir,GoFiles,CgoFiles,ImportPath", "-tags=wireinject " + g.req.Tags, "--"}, unresolved...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = g.req.WD
	cmd.Env = g.req.Env
	t := time.Now()
	data, e := cmd.Output()
	if e != nil {
		return fmt.Errorf("locating %v: %w", unresolved, e)
	}
	logDuration(ctx, "declarations.find", time.Since(t))
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var m packageMeta
		err := dec.Decode(&m)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if len(m.CgoFiles) > 0 {
			return unsupportedError{reason: "cgo dependency"}
		}
		for i, name := range m.GoFiles {
			m.GoFiles[i] = filepath.Join(m.Dir, name)
		}
		m.DepOnly = true
		if e := g.index(&m, false); e != nil {
			return e
		}
	}
	for _, path := range unresolved {
		if g.pkgs[path] == nil {
			return unsupportedError{reason: "unresolved import"}
		}
	}
	return nil
}

// materialize retains source order and positions for the type checker and code generator.
func (g *declarationGraph) materialize() (map[string]*packageMeta, error) {
	if len(g.pkgs) == 0 {
		return nil, unsupportedError{reason: "no injector candidates"}
	}
	out := map[string]*packageMeta{}
	for path, p := range g.pkgs {
		m := p.meta
		m.GoFiles = nil
		for _, f := range p.files {
			if len(f.keep) == 0 {
				continue
			}
			decls := f.file.Decls[:0]
			f.file.Imports = nil
			for _, d := range f.file.Decls {
				if imports, ok := d.(*ast.GenDecl); ok && imports.Tok == token.IMPORT {
					specs := imports.Specs[:0]
					for _, sp := range imports.Specs {
						im := sp.(*ast.ImportSpec)
						source, _ := strconv.Unquote(im.Path.Value)
						if f.used[source] {
							specs = append(specs, sp)
							f.file.Imports = append(f.file.Imports, im)
							m.Imports = append(m.Imports, source)
						}
					}
					imports.Specs = specs
					if len(specs) > 0 {
						decls = append(decls, imports)
					}
				} else if f.keep[d] {
					decls = append(decls, d)
				}
			}
			f.file.Decls = decls
			m.syntax = append(m.syntax, f.file)
			m.GoFiles = append(m.GoFiles, f.path)
		}
		if len(m.syntax) == 0 {
			return nil, unsupportedError{reason: "requires full declaration analysis"}
		}
		out[path] = m
	}

	return out, nil
}

// findInjectors checks directories concurrently without assuming a particular injector filename.
func findInjectors(ctx context.Context, root string) ([]string, error) {
	var mu sync.Mutex
	var result []string
	var first error
	var wg sync.WaitGroup
	sem := make(chan struct{}, 12)
	var walk func(string) error
	// report records failure even when another branch completed successfully.
	report := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if first == nil {
			first = err
		}
	}
	walk = func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		if dir != root {
			for _, e := range entries {
				if e.Name() == "go.mod" {
					return nil
				}
			}
		}
		found := false
		for _, d := range entries {
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				continue
			}
			if d.IsDir() {
				if name == "vendor" || name == "testdata" {
					continue
				}
				child := filepath.Join(dir, name)
				select {
				case sem <- struct{}{}:
					wg.Add(1)
					go func() {
						defer wg.Done()
						defer func() { <-sem }()
						if err := walk(child); err != nil {
							report(err)
						}
					}()
				default:
					if err := walk(child); err != nil {
						return err
					}
				}
				continue
			}
			if found || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			if !d.Type().IsRegular() {
				return unsupportedError{reason: "nonregular source"}
			}
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				return err
			}
			if bytes.Contains(data, []byte("Build")) {
				found = true
			}
		}
		if found {
			mu.Lock()
			result = append(result, dir)
			mu.Unlock()
		}
		return nil
	}
	if err := walk(root); err != nil {
		report(err)
	}
	wg.Wait()
	sort.Strings(result)
	return result, first
}
