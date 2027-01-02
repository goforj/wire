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
	"go/version"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
	"golang.org/x/mod/sumdb/dirhash"
)

// moduleImports resolves only explicit requirements of a single module.
// The Go command handles all downloads and version selection.
type moduleImports struct {
	graph    *moduleGraph
	selected map[string]*goListModule
	sums     map[string]string
	checked  map[string]bool
}

// loadDependencies reads installed sources when every reachable module
// agrees with the versions and checksums in the main module.
func (g *moduleGraph) loadDependencies(ctx context.Context) error {
	start := time.Now()
	if g.manifest.Go == nil || version.Compare("go"+g.manifest.Go.Version, "go1.21") < 0 {
		return fmt.Errorf("module requires Go version selection")
	}
	d := moduleImports{graph: g, selected: make(map[string]*goListModule), checked: make(map[string]bool)}
	for _, r := range g.manifest.Require {
		name, err := module.EscapePath(r.Mod.Path)
		if err != nil {
			return err
		}
		v, err := module.EscapeVersion(r.Mod.Version)
		if err != nil {
			return err
		}
		d.selected[r.Mod.Path] = &goListModule{
			Path: r.Mod.Path, Version: r.Mod.Version,
			Dir:   filepath.Join(g.moduleCache, name+"@"+v),
			GoMod: filepath.Join(g.moduleCache, "cache", "download", name, "@v", v+".mod"),
		}
	}
	for path := range g.external {
		if err := d.add(path); err != nil {
			return err
		}
	}
	if err := g.walkImports(ctx, g.dependencyFiles, d.add); err != nil {
		return err
	}
	logTiming(ctx, "loader.discovery.external.wall", start)
	logInt(ctx, "loader.discovery.packages", len(g.packages))
	return nil
}

// add confines each import to the standard library or a single verified download.
func (d *moduleImports) add(path string) error {
	g := d.graph
	if path == "unsafe" || path == "C" {
		return nil
	}
	// Go must check the main module even for a required submodule. A local
	// directory can provide the very same import as the download.
	if hasModulePrefix(path, g.main.Path) {
		return fmt.Errorf("dependency imports local package %s", path)
	}
	if g.packages[path] != nil {
		return nil
	}
	if err := module.CheckImportPath(path); err != nil {
		return err
	}
	m := &packageMeta{ImportPath: path, DepOnly: true}
	first, _, _ := strings.Cut(path, "/")
	if !strings.Contains(first, ".") {
		m.Dir = filepath.Join(g.build.GOROOT, "src", path)
	} else {
		for prefix := path; ; {
			if mod := d.selected[prefix]; mod != nil {
				// A missing subdirectory rules out an overlapping import
				// only after the parent module has finished extracting.
				if err := d.verify(mod); err != nil {
					return err
				}
				dir := filepath.Join(mod.Dir, filepath.FromSlash(strings.TrimPrefix(path, prefix)))
				if m.Module == nil {
					m.Module, m.Dir = mod, dir
				} else if _, err := os.Stat(dir); !os.IsNotExist(err) {
					return fmt.Errorf("overlapping module roots for %s", path)
				}
			}
			i := strings.LastIndexByte(prefix, '/')
			if i < 0 {
				break
			}
			prefix = prefix[:i]
		}
		if m.Module == nil {
			return fmt.Errorf("missing requirement for %s", path)
		}
	}
	g.packages[path] = m
	g.pending = append(g.pending, m)
	return nil
}

// verify checks the installed module before walking its packages. A version
// conflict, missing checksum or incomplete download needs the Go command.
func (d *moduleImports) verify(m *goListModule) error {
	if d.checked[m.Path] {
		return nil
	}
	if d.sums == nil {
		data, err := os.ReadFile(filepath.Join(d.graph.main.Dir, "go.sum"))
		if err != nil {
			return err
		}
		d.sums = make(map[string]string)
		for line := range strings.Lines(string(data)) {
			fields := strings.Fields(line)
			if len(fields) != 3 {
				return fmt.Errorf("invalid go.sum entry")
			}
			key := fields[0] + " " + fields[1]
			if previous := d.sums[key]; previous != "" && previous != fields[2] {
				return fmt.Errorf("conflicting go.sum entries for %s", key)
			}
			d.sums[key] = fields[2]
		}
	}
	key := m.Path + " " + m.Version
	prefix := strings.TrimSuffix(m.GoMod, ".mod")
	if info, err := os.Stat(m.Dir); err != nil || !info.IsDir() {
		return fmt.Errorf("missing module directory for %s", key)
	}
	if _, err := os.Stat(prefix + ".partial"); !os.IsNotExist(err) {
		return fmt.Errorf("incomplete download for %s", key)
	}
	archive, err := os.ReadFile(prefix + ".ziphash")
	if err != nil || d.sums[key] == "" || d.sums[key] != strings.TrimSpace(string(archive)) {
		return fmt.Errorf("missing or mismatched module checksum for %s", key)
	}
	data, err := os.ReadFile(m.GoMod)
	if err != nil {
		return err
	}
	digest, err := dirhash.Hash1([]string{"go.mod"}, func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil })
	if err != nil || digest != d.sums[key+"/go.mod"] {
		return fmt.Errorf("unverified go.mod for %s", key)
	}
	file, err := modfile.ParseLax(m.GoMod, data, nil)
	if err != nil || file.Module == nil || file.Module.Mod.Path != m.Path {
		return fmt.Errorf("unsupported dependency manifest for %s", key)
	}
	if file.Go != nil {
		m.GoVersion = file.Go.Version
	}
	if err := checkRequirements(d.graph.manifest, file, d.selected); err != nil {
		return err
	}
	d.checked[m.Path] = true
	return nil
}

// checkRequirements leaves the build to Go when a dependency requires a
// newer toolchain or module than the main module's selection allows.
func checkRequirements(main, file *modfile.File, selected map[string]*goListModule) error {
	if file.Go != nil && version.Compare("go"+file.Go.Version, "go"+main.Go.Version) > 0 {
		return fmt.Errorf("%s requires newer Go", file.Module.Mod.Path)
	}
	for _, dep := range file.Require {
		m := selected[dep.Mod.Path]
		if m == nil || m.Main || semver.Compare(dep.Mod.Version, m.Version) <= 0 {
			continue
		}
		if !slices.ContainsFunc(main.Exclude, func(e *modfile.Exclude) bool { return e.Mod == dep.Mod }) {
			return fmt.Errorf("ambiguous version for %s", dep.Mod.Path)
		}
	}
	return nil
}

// dependencyFiles lets go/build select files and resolve build tags.
func (g *moduleGraph) dependencyFiles(m *packageMeta) error {
	bc := g.build
	bc.ReadDir = dependencyEntries
	pkg, err := bc.ImportDir(m.Dir, 0)
	if err != nil {
		return err
	}
	if pkg.Name == "main" || pkg.BinaryOnly {
		return fmt.Errorf("unsupported dependency %s", m.ImportPath)
	}
	m.Name = pkg.Name
	m.SwigFiles, m.SwigCXXFiles = pkg.SwigFiles, pkg.SwigCXXFiles
	for _, file := range pkg.GoFiles {
		m.GoFiles = append(m.GoFiles, filepath.Join(m.Dir, file))
	}
	for _, file := range pkg.CgoFiles {
		m.CgoFiles = append(m.CgoFiles, filepath.Join(m.Dir, file))
	}
	for _, path := range pkg.Imports {
		first, _, _ := strings.Cut(path, "/")
		if m.Module == nil && strings.Contains(first, ".") {
			// Standard library packages import their own vendored modules.
			if m.ImportMap == nil {
				m.ImportMap = make(map[string]string)
			}
			m.ImportMap[path] = "vendor/" + path
			path = m.ImportMap[path]
		}
		m.Imports = append(m.Imports, path)
	}
	return nil
}

// verifyDependencyFiles checks file selection when a launcher can override the
// target just for go list. Even an untagged package can use a different
// API through an import such as syscall.
func (g *moduleGraph) verifyDependencyFiles(m *packageMeta) error {
	fresh := &packageMeta{ImportPath: m.ImportPath, Dir: m.Dir, Module: m.Module}
	if err := g.dependencyFiles(fresh); err != nil {
		return err
	}
	if !slices.Equal(fresh.GoFiles, m.GoFiles) || !slices.Equal(fresh.CgoFiles, m.CgoFiles) ||
		!slices.Equal(fresh.SwigFiles, m.SwigFiles) || !slices.Equal(fresh.SwigCXXFiles, m.SwigCXXFiles) {
		return fmt.Errorf("changed source selection for %s", m.ImportPath)
	}
	return nil
}

// dependencyEntries avoids opening test files and assembly while scanning the
// standard library and downloaded modules for imports.
func dependencyEntries(dir string) ([]fs.FileInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []fs.FileInfo
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || (!strings.HasSuffix(name, ".go") && !isSWIGFile(name)) || strings.HasSuffix(name, "_test.go") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		files = append(files, info)
	}
	return files, nil
}

// isSWIGFile includes native interface definitions that generate Go types.
func isSWIGFile(name string) bool {
	return strings.HasSuffix(name, ".swig") || strings.HasSuffix(name, ".swigcxx")
}
