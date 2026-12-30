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
	"go/importer"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"golang.org/x/tools/go/packages"
)

// LoadInjectorDeclarations keeps source for Wire expressions and uses compiler
// declarations for ordinary dependencies. Go selects and validates the files,
// including bodies, before any syntax can be omitted.
func LoadInjectorDeclarations(ctx context.Context, r PackageLoadRequest) (*RootLoadResult, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !nativeDeclarationSizes(r.Env) {
		return nil, unsupportedError{reason: "target sizes require the existing loader"}
	}
	var meta map[string]*packageMeta
	if r.Discovery != nil {
		meta = r.Discovery.meta
	}
	if len(meta) == 0 {
		var err error
		meta, err = runGoList(ctx, goListRequest{
			WD: r.WD, Env: r.Env, Tags: r.Tags, Patterns: r.Patterns,
			NeedDeps: true, SkipCompiled: true, Fresh: r.FreshDiscovery,
		})
		if err != nil {
			return nil, err
		}
	}
	source, err := sourcePackages(meta, detectModuleRoot(r.WD))
	if err != nil {
		return nil, err
	}
	roots := nonDepRootImportPaths(meta)
	if len(roots) == 0 {
		return nil, unsupportedError{reason: "no declaration roots"}
	}
	targets := make(map[string]struct{}, len(roots))
	for _, path := range roots {
		targets[path] = struct{}{}
	}
	if r.Fset == nil {
		r.Fset = token.NewFileSet()
	}
	l := newCustomTypedGraphLoader(ctx, r.WD, r.Env, r.Fset, meta, targets, r.ParseFile, time.Since(start))
	l.source = source
	l.importer = importer.ForCompiler(r.Fset, "gc", func(path string) (io.ReadCloser, error) {
		m := meta[path]
		if m == nil || m.Export == "" || source[path] {
			return nil, fmt.Errorf("missing compiler declarations for %s", path)
		}
		return os.Open(m.Export)
	})
	// Only packages importing Wire can declare injectors. Other matched packages
	// have already been checked by Go and still need an empty output entry.
	loadStart := time.Now()
	var pkgs []*packages.Package
	for _, path := range roots {
		if !source[path] {
			pkgs = append(pkgs, packageStub(r.Fset, meta[path]))
			continue
		}
		pkg, err := l.loadPackage(path)
		if err != nil {
			return nil, err
		}
		pkgs = append(pkgs, pkg)
	}
	l.stats.rootLoad = time.Since(loadStart)
	logTypedLoadStats(ctx, "declarations", l.stats)
	return &RootLoadResult{Packages: pkgs, Backend: ModeCustom, Discovery: discoverySnapshotForMeta(meta, true)}, nil
}

// nativeDeclarationSizes avoids mixing target-specific compiler constants with
// the host sizes used by the existing source checker after a cached edit.
func nativeDeclarationSizes(env []string) bool {
	if arch := envValue(env, "GOARCH"); arch != "" {
		return arch == runtime.GOARCH
	}
	switch envValue(env, "GOENV") {
	case "off":
		return true
	case "":
		dir, err := os.UserConfigDir()
		if err != nil {
			return false
		}
		_, err = os.Stat(filepath.Join(dir, "go", "env"))
		return os.IsNotExist(err)
	default:
		return false
	}
}

// sourcePackages keeps every path between an injector and a Wire marker.
// Otherwise an imported package could re-export a provider set without its
// defining expression, or expose a second type identity for a source package.
func sourcePackages(meta map[string]*packageMeta, workspace string) (map[string]bool, error) {
	parents := make(map[string][]string)
	source := make(map[string]bool)
	var queue []string
	for path, m := range meta {
		if m == nil || m.Error != nil || (m.Export == "" && path != "unsafe") {
			return nil, unsupportedError{reason: "compiler could not validate " + path}
		}
		if len(m.CgoFiles) != 0 && (!m.DepOnly || isLocalSourcePackage(workspace, m)) {
			return nil, unsupportedError{reason: "local native package " + path}
		}
		// An export is stale after any local edit since the last Go listing.
		// Parents of edited packages must share the new source type identities.
		if packageImportsWire(m) || m.sourceChanged {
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
