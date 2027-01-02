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
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"
)

// loadInjectorDeclarations checks Wire expressions and changed local dependencies
// from source, sharing type identities with previously checked declarations.
func loadInjectorDeclarations(ctx context.Context, r PackageLoadRequest) (*PackageLoadResult, error) {
	// Check and show have no generated file. Preserve their checked imports
	// in the existing discovery entry so a second invocation can reuse them.
	var cache *CachedRequest[struct{}]
	if r.Discovery == nil && !r.FreshDiscovery {
		var err error
		cache, err = DiscoverGeneration[struct{}](ctx, r, "", nil)
		if err != nil {
			return nil, err
		}
		r.Discovery = cache.Discovery()
	}
	if d := r.Discovery; d != nil {
		for path := range r.SourcePackages {
			if m := d.meta[path]; !d.cacheTypes || m == nil || len(m.Declarations) != 0 {
				return reloadSource(ctx, r)
			}
		}
	}
	result, err := checkDeclarations(ctx, r)
	if err != nil {
		return nil, err
	}
	if r.Discovery != nil && slices.ContainsFunc(result.Packages, importedErrorPosition) {
		return reloadSource(ctx, r)
	}
	if cache != nil && (!cache.reused || cache.snapshot.typesUpdated) && ctx.Err() == nil {
		if err := cache.store(nil, false); err != nil {
			debugf(ctx, "loader.discovery.write_error=%q", err)
		}
	}
	return result, nil
}

var errNative = errors.New("native bindings require generated Go sources")

// checkDeclarations asks Go for generated Go files only if the type checker
// reaches cgo or SWIG. These files can depend on untracked headers.
func checkDeclarations(ctx context.Context, r PackageLoadRequest) (*PackageLoadResult, error) {
	result, err := loadPackagesCustom(ctx, r, true)
	if !errors.Is(err, errNative) {
		return result, err
	}
	if r.Discovery != nil {
		r.Discovery.stale.Store(true)
	}
	if r.Discovery != nil && r.Discovery.withBindings != nil {
		r.Discovery, err = r.Discovery.withBindings(ctx)
	} else {
		r.Discovery = &DiscoverySnapshot{}
		r.Discovery.meta, err = goList(ctx, goListRequest{WD: r.WD, Env: r.Env, Tags: r.Tags, Patterns: r.Patterns, sourceOnly: true})
	}
	if err != nil {
		return nil, err
	}
	if err := prepareNativeSources(r.Discovery.meta); err != nil {
		return nil, err
	}
	return loadPackagesCustom(ctx, r, true)
}

// prepareNativeSources reports Go's original build failure before a dependent
// package can obscure it with a missing generated file.
func prepareNativeSources(meta map[string]*packageMeta) error {
	paths := slices.Sorted(maps.Keys(meta))
	for _, path := range paths {
		if m := meta[path]; m.needsGeneratedGo() && m.Error != nil {
			return m.Error.diagnostic()
		}
	}
	for _, path := range paths {
		m := meta[path]
		if !m.needsGeneratedGo() {
			continue
		}
		if len(m.CompiledGoFiles) == 0 {
			return fmt.Errorf("missing generated Go source for %s", m.ImportPath)
		}
		// Keep the original directory for wire_gen.go. Only the checker
		// reads CompiledGoFiles, where cgo has already replaced import "C".
		m.GoFiles = append(m.GoFiles, m.CgoFiles...)
		m.CgoFiles, m.SwigFiles, m.SwigCXXFiles = nil, nil, nil
		m.Imports = slices.DeleteFunc(m.Imports, func(path string) bool { return path == "C" })
	}
	return nil
}

// targetSizes reuses the selected architecture because rereading GOENV
// could change array bounds after Wire has validated the cached files.
func targetSizes(ctx context.Context, req PackageLoadRequest) (types.Sizes, error) {
	var arch string
	if req.Discovery != nil {
		arch = req.Discovery.goarch
	}
	if arch == "" {
		out, err := goOutput(ctx, goListRequest{WD: req.WD, Env: req.Env}, "env", "GOARCH")
		if err != nil {
			return nil, fmt.Errorf("go env GOARCH: %w", err)
		}
		arch = strings.TrimSpace(string(out))
	}
	sizes := types.SizesFor("gc", arch)
	if sizes == nil {
		return nil, fmt.Errorf("unsupported target architecture %q", arch)
	}
	return sizes, nil
}

// importedErrorPosition catches secondary errors that point outside the
// checked injector, such as a method colliding with an imported struct field.
func importedErrorPosition(pkg *packages.Package) bool {
	if len(pkg.Syntax) == 0 {
		return false
	}
	for _, issue := range pkg.TypeErrors {
		if !slices.ContainsFunc(pkg.Syntax, func(f *ast.File) bool {
			return f.FileStart <= issue.Pos && issue.Pos < f.FileEnd
		}) {
			return true
		}
	}
	return false
}

// DeclarationPositions recovers the columns omitted by Go's export data
// without rechecking a package. A line directive can name an unrelated file,
// so only read files selected for this package. A miss triggers a source load.
func (d *DiscoverySnapshot) DeclarationPositions(fset *token.FileSet, pkg, filename string) map[string]token.Pos {
	if !slices.Contains(metaFiles(d.meta[pkg]), filename) {
		return nil
	}
	src, err := d.readSource(filename)
	if err != nil || d.stale.Load() {
		return nil
	}
	file, err := parseGoSourceFile(fset, nil, filename, src)
	if err != nil {
		return nil
	}
	names := make(map[string]token.Pos)
	for _, decl := range file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if decl.Recv == nil {
				names[decl.Name.Name] = decl.Name.Pos()
			}
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				if typ, ok := spec.(*ast.TypeSpec); ok {
					names[typ.Name.Name] = typ.Name.Pos()
				}
			}
		}
	}
	return names
}

// reloadSource recovers exact declaration columns when the request cache
// contains only a direct import's API and omits its transitive dependencies.
func reloadSource(ctx context.Context, r PackageLoadRequest) (*PackageLoadResult, error) {
	r.Discovery.stale.Store(true)
	r.Discovery, r.FreshDiscovery = nil, true
	return checkDeclarations(ctx, r)
}

// declarationBundle records package membership separately so Wire can decide
// which imports need fresh types before decoding the saved references.
type declarationBundle struct {
	Paths []string
	Data  []byte
}

// recheckBodies checks edited packages for errors such as an unused import.
// Each check borrows its imports but keeps its own types separate. Replacing
// a named type would break its identity in the cached importers.
func (l *customTypedGraphLoader) recheckBodies(checked map[string]bool) (int, bool) {
	var count int
	for path := range checked {
		m := l.meta[path]
		if !m.bodyChanged {
			continue
		}
		w := *l
		w.source = map[string]bool{path: true}
		w.packages = make(map[string]*packages.Package)
		w.typesPkgs = make(map[string]*types.Package, len(m.Imports))
		for _, dep := range m.Imports {
			w.typesPkgs[dep] = l.typesPkgs[dep]
		}
		pkg, err := w.loadPackage(path)
		l.stats = w.stats
		// A save between validation and parsing may have changed the signature.
		if err != nil || pkg.IllTyped || pkg.TypesInfo != nil || l.discovery.stale.Load() {
			return 0, false
		}
		count++
	}
	return count, true
}

// useDeclarations checks fresh imports once. On edits, the importer shares
// identities with the local declarations restored from the same request.
func (l *customTypedGraphLoader) useDeclarations(req PackageLoadRequest) error {
	d := req.Discovery
	var checked map[string]bool
	if d != nil && d.cacheTypes {
		if len(d.localTypes.Data) == 0 {
			l.reusable = make(map[string]*types.Package)
		} else {
			checked = make(map[string]bool, len(d.localTypes.Paths))
			for _, path := range d.localTypes.Paths {
				checked[path] = true
			}
		}
	}
	// A fresh graph still includes imports used only in function bodies.
	// A saved graph has already been trimmed to the direct declarations.
	if checked == nil && !hasDeclarations(l.meta) {
		return l.checkSourceGraph()
	}
	source, err := sourcePackages(l.meta, l.workspace, req.SourcePackages, checked)
	if err != nil {
		return err
	}
	l.source = source
	if checked == nil {
		return nil
	}
	if err := l.restoreDeclarations(d.localTypes, checked); err != nil {
		d.localTypes = declarationBundle{}
		return err
	}
	rechecked, ok := l.recheckBodies(checked)
	if !ok {
		// Rebuild the local import chain to report the original error.
		// The cached external declarations are still valid.
		clear(l.typesPkgs)
		d.localTypes = declarationBundle{}
		l.reusable = make(map[string]*types.Package)
		l.source, err = sourcePackages(l.meta, l.workspace, req.SourcePackages, nil)
		return err
	}
	if reused := len(checked) - rechecked; reused > 0 {
		logInt(l.ctx, "loader.declarations.reused", reused)
	}
	if len(checked) == len(d.localTypes.Paths) {
		if rechecked > 0 {
			d.typesUpdated = true
		}
		return nil
	}
	// Merge the untouched packages with their rechecked neighbors.
	// A request for source positions alone does not change the types.
	if len(req.SourcePackages) == 0 {
		l.reusable = make(map[string]*types.Package, len(d.localTypes.Paths))
		for path := range checked {
			l.reusable[path] = l.typesPkgs[path]
		}
	}
	return nil
}

// hasDeclarations distinguishes a compact selection from an unprocessed one.
func hasDeclarations(meta map[string]*packageMeta) bool {
	for _, m := range meta {
		if m != nil && len(m.Declarations) != 0 {
			return true
		}
	}
	return false
}

// restoreDeclarations seeds the bundle with the type identities used by the
// remaining source files. For example, a local alias of time.Time must point
// at exactly the same type as a direct import of time by the injector.
func (l *customTypedGraphLoader) restoreDeclarations(saved declarationBundle, checked map[string]bool) error {
	for path, m := range l.meta {
		if !l.source[path] && !m.bodyChanged {
			continue
		}
		for _, dep := range m.Imports {
			if l.source[dep] || checked[dep] || dep == "unsafe" {
				continue
			}
			pkg, err := l.importDeclarations(dep)
			if err != nil {
				return err
			}
			l.typesPkgs[dep] = pkg
			for _, ref := range pkg.Imports() {
				l.typesPkgs[ref.Path()] = ref
			}
		}
	}
	pkgs, err := gcexportdata.ReadBundle(bytes.NewReader(saved.Data), l.fset, l.typesPkgs)
	if err != nil {
		return fmt.Errorf("read local declarations: %w", err)
	}
	if len(pkgs) != len(checked) {
		return fmt.Errorf("incomplete local declarations")
	}
	for _, pkg := range pkgs {
		if !checked[pkg.Path()] {
			return fmt.Errorf("unexpected local declarations for %s", pkg.Path())
		}
	}
	for path := range l.source {
		delete(l.typesPkgs, path)
		delete(checked, path)
	}
	return nil
}

// saveDeclarations stores ordinary local packages after a successful check.
// A shared bundle avoids duplicating named types across individual files.
func (l *customTypedGraphLoader) saveDeclarations(d *DiscoverySnapshot) {
	paths := slices.Sorted(maps.Keys(l.reusable))
	pkgs := make([]*types.Package, 0, len(paths))
	for _, path := range paths {
		pkgs = append(pkgs, l.reusable[path])
	}
	var buf bytes.Buffer
	if err := gcexportdata.WriteBundle(&buf, l.fset, pkgs); err != nil {
		debugf(l.ctx, "loader.declarations.save_error=%q", err)
		return
	}
	d.localTypes = declarationBundle{Paths: paths, Data: buf.Bytes()}
	d.typesUpdated = true
}

// importDeclarations preserves the type identities already shared with local
// packages. A transitive reference can be incomplete until imported directly.
func (l *customTypedGraphLoader) importDeclarations(path string) (*types.Package, error) {
	if l.source[path] {
		return nil, fmt.Errorf("package %s requires source", path)
	}
	if p := l.typesPkgs[path]; p != nil && p.Complete() {
		return p, nil
	}
	if m := l.meta[path]; m != nil && len(m.Declarations) > 0 {
		return gcexportdata.Read(bytes.NewReader(m.Declarations), l.fset, l.typesPkgs, path)
	}
	return nil, fmt.Errorf("missing checked declarations for %s", path)
}

// canReuseImports keeps source-only packages and their importers together.
// An exported reference to a provider set cannot replace its Wire expression.
func (l *customTypedGraphLoader) canReuseImports(m *packageMeta) bool {
	for _, dep := range m.Imports {
		if l.source[dep] && l.reusable[dep] == nil {
			return false
		}
	}
	return true
}

// sourcePackages keeps every path between an injector and a Wire marker.
// Otherwise an imported package could re-export a provider set without its
// defining expression, or expose a second type identity for a source package.
func sourcePackages(meta map[string]*packageMeta, workspace string, required, checked map[string]bool) (map[string]bool, error) {
	parents := make(map[string][]string)
	source := make(map[string]bool)
	var queue []string
	for path, m := range meta {
		if m == nil {
			return nil, fmt.Errorf("missing package metadata for %s", path)
		}
		if path == "unsafe" {
			continue
		}
		// Go can match a package containing only tests. Keep its result
		// slot without letting it satisfy a non-test import.
		if !m.DepOnly && m.Error == nil && m.Name != "" && len(m.GoFiles) == 0 && !m.needsGeneratedGo() {
			continue
		}
		local := isLocalSourcePackage(workspace, m)
		if (!checked[path] && (local || !m.DepOnly)) || needsWireSource(m) || m.sourceChanged || required[path] {
			source[path] = true
			queue = append(queue, path)
		}
		for _, dep := range m.Imports {
			parents[dep] = append(parents[dep], path)
		}
	}
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		for _, parent := range parents[path] {
			if !source[parent] {
				source[parent] = true
				queue = append(queue, parent)
			}
		}
	}

	return source, nil
}
