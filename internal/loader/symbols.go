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
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"golang.org/x/tools/go/gcexportdata"
)

// LoadInjectorDeclarations checks Wire expressions and changed local dependencies
// from source, sharing type identities with previously checked declarations.
func LoadInjectorDeclarations(ctx context.Context, r PackageLoadRequest) (*PackageLoadResult, error) {
	if !nativeDeclarationSizes(r.Env) {
		return nil, unsupportedError{reason: "target sizes require the existing loader"}
	}
	return loadPackagesCustom(ctx, r, true)
}

// useDeclarations shares one type identity per path. Cached declarations and
// compiler exports follow the same invalidation rule for source edits.
func (l *customTypedGraphLoader) useDeclarations(req PackageLoadRequest) error {
	var checked map[string]bool
	if d := req.Discovery; d != nil && d.cacheTypes {
		if len(d.localTypes) == 0 {
			l.reusable = make(map[string]*types.Package)
		} else {
			pkgs, err := gcexportdata.ReadBundle(bytes.NewReader(d.localTypes), l.fset, l.typesPkgs)
			if err != nil {
				d.localTypes = nil
				return fmt.Errorf("read local declarations: %w", err)
			}
			checked = make(map[string]bool, len(pkgs))
			for _, pkg := range pkgs {
				checked[pkg.Path()] = true
			}
		}
	}
	source, err := sourcePackages(l.meta, l.workspace, req.SourcePackages, checked)
	if err != nil {
		return err
	}
	for path := range source {
		delete(l.typesPkgs, path)
		delete(checked, path)
	}
	if len(checked) > 0 {
		logInt(l.ctx, "loader.declarations.reused", len(checked))
	}
	l.source = source
	return nil
}

// saveDeclarations stores ordinary local packages once per package selection.
// A shared bundle avoids duplicating named types across individual files.
func (l *customTypedGraphLoader) saveDeclarations(d *DiscoverySnapshot) {
	pkgs := make([]*types.Package, 0, len(l.reusable))
	for _, path := range slices.Sorted(maps.Keys(l.reusable)) {
		pkgs = append(pkgs, l.reusable[path])
	}
	var buf bytes.Buffer
	if err := gcexportdata.WriteBundle(&buf, l.fset, pkgs); err != nil {
		debugf(l.ctx, "loader.declarations.save_error=%q", err)
		return
	}
	d.localTypes = buf.Bytes()
}

// importDeclarations shares one type map across compiler exports and local
// declarations, including partially decoded packages mentioned by aliases.
func (l *customTypedGraphLoader) importDeclarations(path string) (*types.Package, error) {
	if p := l.typesPkgs[path]; p != nil && p.Complete() {
		return p, nil
	}
	m := l.meta[path]
	if m == nil || m.Export == "" || l.source[path] {
		return nil, fmt.Errorf("missing compiler declarations for %s", path)
	}
	f, err := os.Open(m.Export)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := gcexportdata.NewReader(f)
	if err != nil {
		return nil, err
	}
	return gcexportdata.Read(data, l.fset, l.typesPkgs, path)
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
		unbuilt := m.Export == "" && path != "unsafe"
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
