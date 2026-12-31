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
	"go/build"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/sumdb/dirhash"
)

// dependencyFixture builds the same download records used by a module proxy,
// without relying on the developer's cache or a network connection.
func dependencyFixture(t *testing.T, manifest string) (*moduleGraph, *goListModule) {
	t.Helper()
	req := moduleRequest(t, ".")
	cache := t.TempDir()
	g, err := newModuleGraph(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	g.moduleCache = cache
	g.external["example.org/lib"] = true
	m := recordDownload(t, g, "example.org/lib", manifest)
	writeTestFile(t, filepath.Join(m.Dir, "lib.go"), "package lib\nconst X = 42\n")
	writeTestFile(t, filepath.Join(m.Dir, "lib_test.go"), "package lib_test\nimport _ \"ignored.example/pkg\"\n")
	return g, m
}

// recordDownload keeps the cached archive metadata independent of extraction.
func recordDownload(t *testing.T, g *moduleGraph, path, manifest string) *goListModule {
	t.Helper()
	if err := g.manifest.AddRequire(path, "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	m := &goListModule{Path: path, Version: "v1.0.0",
		Dir:   filepath.Join(g.moduleCache, path+"@v1.0.0"),
		GoMod: filepath.Join(g.moduleCache, "cache/download", path, "@v/v1.0.0.mod")}
	writeTestFile(t, m.GoMod, manifest)
	writeTestFile(t, strings.TrimSuffix(m.GoMod, ".mod")+".ziphash", "h1:fixture")
	hash, err := dirhash.Hash1([]string{"go.mod"}, func(string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewBufferString(manifest)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sums := filepath.Join(g.main.Dir, "go.sum")
	data, err := os.ReadFile(sums)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	writeTestFile(t, sums, string(data)+fmt.Sprintf("%s v1.0.0 h1:fixture\n%s v1.0.0/go.mod %s\n", path, path, hash))
	return m
}

// TestDependencySelection requires Go to resolve every ambiguous selection.
// Direct reads are limited to complete downloads pinned in the project's sums.
func TestDependencySelection(t *testing.T) {
	const manifest = "module example.org/lib\n\ngo 1.25.0\n"
	g, m := dependencyFixture(t, manifest)
	if err := g.loadDependencies(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.packages[m.Path]; got == nil || got.Dir != m.Dir || got.Name != "lib" || !got.DepOnly || len(got.GoFiles) != 1 || len(got.Imports) != 0 || got.Export != "" {
		t.Fatalf("dependency: %+v", got)
	}
	for _, test := range []struct {
		name, contents, message string
	}{
		{"malformed", "invalid go.mod", "unsupported dependency manifest"},
		{"wrong module", "module example.org/different\n", "unsupported dependency manifest"},
		{"needs newer Go", "module example.org/lib\ngo 1.99.0\n", "requires newer Go"},
		{"conflicting requirement", manifest + "require example.org/lib v1.2.0\n", "ambiguous version"},
		{"partial", manifest, "incomplete download"},
		{"invalid sum", manifest, "invalid go.sum entry"},
		{"conflicting sum", manifest, "conflicting go.sum entries"},
		{"wrong archive", manifest, "mismatched module checksum"},
		{"changed manifest", manifest, "unverified go.mod"},
		{"old main", manifest, "requires Go version selection"},
		{"unknown module", manifest, "missing requirement"},
		{"local cycle", manifest, "dependency imports local"},
		{"main package", manifest, "unsupported dependency"},
	} {
		t.Run(test.name, func(t *testing.T) {
			g, m := dependencyFixture(t, test.contents)
			sum := filepath.Join(g.main.Dir, "go.sum")
			prefix := strings.TrimSuffix(m.GoMod, ".mod")
			switch test.name {
			case "partial":
				writeTestFile(t, prefix+".partial", "")
			case "invalid sum":
				writeTestFile(t, sum, "malformed\n")
			case "conflicting sum":
				writeTestFile(t, sum, "example.org/lib v1.0.0 h1:sum1\nexample.org/lib v1.0.0 h1:sum2\n")
			case "wrong archive":
				writeTestFile(t, prefix+".ziphash", "h1:modified")
			case "changed manifest":
				writeTestFile(t, m.GoMod, manifest+"// changed\n")
			case "old main":
				g.manifest.Go = &modfile.Go{Version: "1.20"}
			case "unknown module":
				g.manifest.Require = nil
			case "local cycle":
				writeTestFile(t, filepath.Join(m.Dir, "lib.go"), "package lib\nimport _ \"example.org/app\"\n")
			case "main package":
				writeTestFile(t, filepath.Join(m.Dir, "lib.go"), "package main\n")
			}
			if err := g.loadDependencies(t.Context()); err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("wanted %q, got %v", test.message, err)
			}
		})
	}
}

// TestSplitModuleSelection keeps the direct path for an installed parent
// only when its contents rule out an ambiguous import.
func TestSplitModuleSelection(t *testing.T) {
	for _, state := range []string{"absent", "unextracted", "partial", "overlap", "distinct"} {
		t.Run(state, func(t *testing.T) {
			g, _ := dependencyFixture(t, "module example.org/lib\ngo 1.25.0\n")
			parent := recordDownload(t, g, "example.org", "module example.org\ngo 1.25.0\n")
			switch state {
			case "absent":
				if err := os.Remove(parent.GoMod); err != nil {
					t.Fatal(err)
				}
			case "partial", "distinct":
				writeTestFile(t, filepath.Join(parent.Dir, "other.go"), "package other\n")
				if state == "partial" {
					writeTestFile(t, strings.TrimSuffix(parent.GoMod, ".mod")+".partial", "")
				}
			case "overlap":
				writeTestFile(t, filepath.Join(parent.Dir, "lib/lib.go"), "package lib\n")
			}
			if err := g.loadDependencies(t.Context()); (err == nil) != (state == "distinct") {
				t.Fatalf("parent %s: %v", state, err)
			}
		})
	}
}

// TestVerifyDependencyFiles checks that selective loading preserves the
// distinction between ordinary Go files and native bindings.
func TestVerifyDependencyFiles(t *testing.T) {
	g := moduleGraph{build: build.Default}
	dir := t.TempDir()
	path := filepath.Join(dir, "lib.go")
	writeTestFile(t, path, "package lib\n")
	m := packageMeta{ImportPath: "example.org/lib", Dir: dir, GoFiles: []string{path}}
	if err := g.verifyDependencyFiles(&m); err != nil {
		t.Fatal(err)
	}
	for _, alter := range []func(*packageMeta){
		func(p *packageMeta) { p.GoFiles = nil },
		func(p *packageMeta) { p.CgoFiles = []string{"c.go"} },
		func(p *packageMeta) { p.SwigFiles = []string{"lib.swig"} },
		func(p *packageMeta) { p.SwigCXXFiles = []string{"lib.swigcxx"} },
		func(p *packageMeta) { p.Dir = filepath.Join(dir, "absent") },
	} {
		changed := m
		alter(&changed)
		if err := g.verifyDependencyFiles(&changed); err == nil {
			t.Errorf("accepted a different dependency selection: %+v", changed)
		}
	}
}

// TestReplacementSelection rejects an indexed graph even when a stale
// replacement directory still contains files with the expected names.
func TestReplacementSelection(t *testing.T) {
	req := moduleRequest(t, ".")
	g, err := newModuleGraph(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(req.WD, "lib")
	path := filepath.Join(dir, "lib.go")
	writeTestFile(t, path, "package lib\nimport _ \"fmt\"\n")
	old := packageMeta{Dir: dir, Name: "lib", ImportPath: "example.org/lib", Module: &goListModule{Path: "example.org/lib"}, GoFiles: []string{path}, Imports: []string{"fmt"}}
	if !g.matchesReplacement(&old) {
		t.Fatal("ordinary replacement required another selection")
	}
	for _, tc := range []struct {
		name string
		edit func(*packageMeta)
	}{
		{"name", func(m *packageMeta) { m.Name = "old" }},
		{"files", func(m *packageMeta) { m.GoFiles = nil }},
		{"imports", func(m *packageMeta) { m.Imports = []string{"log"} }},
		{"remapped", func(m *packageMeta) { m.ImportMap = map[string]string{"fmt": "vendor/fmt"} }},
		{"native", func(m *packageMeta) { m.CgoFiles = []string{"native.go"} }},
		{"missing", func(m *packageMeta) { m.Dir = filepath.Join(dir, "absent") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := old
			tc.edit(&m)
			if g.matchesReplacement(&m) {
				t.Fatalf("accepted stale replacement %+v", m)
			}
		})
	}
}

// TestReplacementMetadata verifies Go selects the replacement while Wire
// obtains the declarations without requesting a compiled archive.
func TestReplacementMetadata(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\nreplace example.org/lib => ./replacement\n")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib\"\n")
	writeTestFile(t, filepath.Join(req.WD, "replacement/go.mod"), "module example.org/lib\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(req.WD, "replacement/lib.go"), "package lib\n")
	graph, err := listModule(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	meta := graph.packages
	m := meta["example.org/lib"]
	if m == nil || m.Module == nil || m.Module.Replace == nil || m.Export != "" || len(m.GoFiles) != 1 {
		t.Fatalf("replacement: %+v", m)
	}
}
