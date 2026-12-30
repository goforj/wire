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
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// LoadInjectorDeclarations keeps source for Wire expressions and uses compiler
// declarations for ordinary dependencies. Go selects and validates the files,
// including bodies, before any syntax can be omitted.
func LoadInjectorDeclarations(ctx context.Context, r PackageLoadRequest) (*PackageLoadResult, error) {
	if !nativeDeclarationSizes(r.Env) {
		return nil, unsupportedError{reason: "target sizes require the existing loader"}
	}
	return loadPackagesCustom(ctx, r, true)
}

// useCompilerDeclarations keeps one importer for all ordinary dependencies
// so aliases and method sets refer to the same type identities.
func (l *customTypedGraphLoader) useCompilerDeclarations(required map[string]bool) error {
	source, err := sourcePackages(l.meta, l.workspace, required)
	if err != nil {
		return err
	}
	l.source = source
	l.importer = importer.ForCompiler(l.fset, "gc", func(path string) (io.ReadCloser, error) {
		m := l.meta[path]
		if m == nil || m.Export == "" || source[path] {
			return nil, fmt.Errorf("missing compiler declarations for %s", path)
		}
		return os.Open(m.Export)
	})
	return nil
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
func sourcePackages(meta map[string]*packageMeta, workspace string, required map[string]bool) (map[string]bool, error) {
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
		if packageImportsWire(m) || m.sourceChanged || required[path] {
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
