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
	"fmt"
	"go/ast"
	"go/importer"
	"go/types"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"
)

// LoadInjectorDeclarations checks Wire expressions and changed local dependencies
// from source, sharing type identities with previously checked declarations.
func LoadInjectorDeclarations(ctx context.Context, r PackageLoadRequest) (*PackageLoadResult, error) {
	if !nativeDeclarationSizes(r.Env) {
		return nil, unsupportedError{reason: "target sizes require the existing loader"}
	}
	if d := r.Discovery; d != nil && d.sourceOnly {
		for path := range r.SourcePackages {
			if m := d.meta[path]; m == nil || len(m.Declarations) != 0 {
				return reloadSource(ctx, r)
			}
		}
	}
	result, err := loadPackagesCustom(ctx, r, true)
	if err == nil && r.Discovery != nil && result.SourceInjector && importedErrorPosition(result.Packages[0]) {
		return reloadSource(ctx, r)
	}
	return result, err
}

// importedErrorPosition catches secondary errors that point outside the
// checked injector, such as a method colliding with an imported struct field.
func importedErrorPosition(pkg *packages.Package) bool {
	for _, issue := range pkg.TypeErrors {
		if !slices.ContainsFunc(pkg.Syntax, func(f *ast.File) bool {
			return f.FileStart <= issue.Pos && issue.Pos < f.FileEnd
		}) {
			return true
		}
	}
	return false
}

// reloadSource recovers exact declaration columns when the request cache
// contains only a direct import's API and omits its transitive dependencies.
func reloadSource(ctx context.Context, r PackageLoadRequest) (*PackageLoadResult, error) {
	r.Discovery.reselected = true
	r.Discovery, r.FreshDiscovery = nil, true
	return loadPackagesCustom(ctx, r, true)
}

// declarationBundle records package membership separately so Wire can decide
// which imports need fresh compiler types before decoding the saved references.
type declarationBundle struct {
	Paths []string
	Data  []byte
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
	if req.sourceOnly() {
		for path, m := range l.meta {
			if m == nil || m.Error != nil {
				return unsupportedError{reason: "incomplete package selection for " + path}
			}
			if path != "unsafe" && !isLocalSourcePackage(l.workspace, m) && len(m.Declarations) == 0 {
				return l.checkSourceGraph()
			}
		}
	}
	source, err := sourcePackages(l.meta, l.workspace, req.SourcePackages, checked)
	if err != nil {
		return err
	}
	l.source = source
	l.compiler = importer.ForCompiler(l.fset, "gc", func(path string) (io.ReadCloser, error) {
		m := l.meta[path]
		if m == nil || m.Export == "" || source[path] {
			return nil, fmt.Errorf("missing compiler declarations for %s", path)
		}
		return os.Open(m.Export)
	})
	if checked != nil {
		if err := l.restoreDeclarations(d.localTypes, checked); err != nil {
			d.localTypes = declarationBundle{}
			return err
		}
	}
	return nil
}

// restoreDeclarations seeds the bundle with the type identities used by the
// remaining source files. For example, a local alias of time.Time must point
// at exactly the same type as a direct import of time by the injector.
func (l *customTypedGraphLoader) restoreDeclarations(saved declarationBundle, checked map[string]bool) error {
	for path := range l.source {
		for _, dep := range l.meta[path].Imports {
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
	if len(checked) > 0 {
		logInt(l.ctx, "loader.declarations.reused", len(checked))
	}
	return nil
}

// saveDeclarations stores ordinary local packages once per package selection.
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
}

// importDeclarations preserves the type identities already shared with local
// packages. A transitive reference can be incomplete until imported directly.
func (l *customTypedGraphLoader) importDeclarations(path string) (*types.Package, error) {
	if p := l.typesPkgs[path]; p != nil && p.Complete() {
		return p, nil
	}
	if m := l.meta[path]; m != nil && len(m.Declarations) > 0 {
		return gcexportdata.Read(bytes.NewReader(m.Declarations), l.fset, l.typesPkgs, path)
	}
	return l.compiler.Import(path)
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

// nativeDeclarationSizes avoids mixing target-specific compiler constants with
// the host sizes used by the existing source checker after a cached edit.
func nativeDeclarationSizes(env []string) bool {
	if len(env) == 0 {
		env = os.Environ()
	}
	if arch := envValue(env, "GOARCH"); arch != "" {
		return arch == runtime.GOARCH
	}
	config := envValue(env, "GOENV")
	switch config {
	case "off":
		return true
	case "":
		dir, err := os.UserConfigDir()
		if err != nil {
			return false
		}
		config = filepath.Join(dir, "go", "env")
	default:
		if !filepath.IsAbs(config) {
			return false
		}
	}
	// Unrelated settings such as GOPRIVATE do not change type sizes. Let
	// Go interpret architecture overrides rather than parsing its config.
	data, err := os.ReadFile(config)
	return os.IsNotExist(err) || err == nil && !bytes.Contains(data, []byte("GOARCH="))
}

// canCheckLocalSource requires a complete Go file set. External dependencies
// can need compiler-specific imports, native code or target-specific constants.
func canCheckLocalSource(workspace string, m *packageMeta) bool {
	return len(m.GoFiles) > 0 && len(m.CgoFiles) == 0 && len(m.ImportMap) == 0 && isLocalSourcePackage(workspace, m)
}

// sourcePackages keeps every path between an injector and a Wire marker.
// Otherwise an imported package could re-export a provider set without its
// defining expression, or expose a second type identity for a source package.
func sourcePackages(meta map[string]*packageMeta, workspace string, required, checked map[string]bool) (map[string]bool, error) {
	parents := make(map[string][]string)
	source := make(map[string]bool)
	var queue []string
	for path, m := range meta {
		if m == nil || m.Error != nil {
			return nil, unsupportedError{reason: "compiler could not validate " + path}
		}
		unbuilt := m.Export == "" && len(m.Declarations) == 0 && path != "unsafe"
		if unbuilt && !canCheckLocalSource(workspace, m) {
			return nil, unsupportedError{reason: "missing compiler export for " + path}
		}
		if len(m.CgoFiles) != 0 && (!m.DepOnly || isLocalSourcePackage(workspace, m)) {
			return nil, unsupportedError{reason: "local native package " + path}
		}
		// An export is stale after any local edit since the last selection.
		// Parents of edited packages must share the new source type identities.
		if unbuilt && !checked[path] || packageImportsWire(m) || m.sourceChanged || required[path] {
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

	for path := range source {
		if len(meta[path].CgoFiles) > 0 || len(meta[path].ImportMap) != 0 {
			return nil, unsupportedError{reason: "native or remapped source in " + path}
		}
	}
	return source, nil
}
