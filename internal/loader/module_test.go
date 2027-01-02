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
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"
)

// moduleRequest creates a native module that can be selected independently
// of the developer's workspace and build flags.
func moduleRequest(t *testing.T, patterns ...string) goListRequest {
	t.Helper()
	dir := canonicalLoaderPath(t.TempDir())
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.org/app\n\ngo 1.25.0\n")
	return goListRequest{WD: dir, Patterns: patterns, SkipCompiled: true, Env: append(os.Environ(), "GOWORK=off", "GOENV=off", "GOFLAGS=", "WIRE_LOADER_MODE=auto")}
}

// TestDeclarationModuleSelection compares all selected packages and files
// against Go, including the distinction between roots and dependencies.
func TestDeclarationModuleSelection(t *testing.T) {
	req := moduleRequest(t, "./app")
	req.Tags = "extra"
	files := map[string]string{
		"app/wire.go":                    "//go:build wireinject\n\npackage app\nimport \"example.org/app/lib\"\nvar Value = lib.New()\n",
		"app/wire_gen.go":                "//go:build !wireinject\n\npackage app\nvar Bad = nope\n",
		"lib/lib.go":                     "package lib\nimport \"cmp\"\nfunc New() int { return cmp.Or(Feature, 1) }\n",
		"lib/feature.go":                 "//go:build extra\n\npackage lib\nconst Feature=3\n",
		"lib/other.go":                   "//go:build !extra\n\npackage lib\nconst Feature=0\n",
		"lib/os_" + runtime.GOOS + ".go": "package lib\n",
		"lib/lib_test.go":                "package lib_test\n",
		"lib/_hidden.go":                 "package wrong\n",
		"other/other.go":                 "package other\n",
		"other/testdata/skip.go":         "package skip\n",
		"other/_test/skip.go":            "package skip\n",
		"other/.test/skip.go":            "package skip\n",
		"nested/go.mod":                  "module example.org/nested\n",
		"nested/skip.go":                 "package skip\n",
	}
	for name, src := range files {
		writeTestFile(t, filepath.Join(req.WD, name), src)
	}
	for _, patterns := range [][]string{
		{"./app"}, {"./..."}, {"./app", "./lib"}, {"./other/..."},
		{"./app", "./other/testdata/...", "./other/.test/...", "./other/_test/..."},
		{"./other/testdata", "./other/.test", "./other/_test"},
	} {
		req.Patterns = patterns
		graph, err := listModule(t.Context(), req)
		if err != nil {
			t.Fatalf("%v: %v", patterns, err)
		}
		got := graph.packages
		want, err := goList(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("%v: got %d packages, want %d", patterns, len(got), len(want))
		}
		for path, ref := range want {
			m := got[path]
			if m == nil || m.Name != ref.Name || m.Dir != ref.Dir || m.DepOnly != ref.DepOnly || !slices.Equal(m.GoFiles, ref.GoFiles) || !slices.Equal(m.Imports, ref.Imports) || !reflect.DeepEqual(m.Module, ref.Module) {
				t.Fatalf("%v: package %q differs: got %+v, want %+v", patterns, path, m, ref)
			}
			if m.Module != nil && m.Module.Main {
				if m.Export != "" {
					t.Fatalf("loaded compiler export for local source %s", path)
				}
			} else if m.Export != ref.Export {
				t.Fatalf("wrong compiler export for %s", path)
			}
		}
	}
}

// TestShortModulePaths compares local import resolution with Go when the
// module has no domain. Downloaded modules still need valid download paths.
func TestShortModulePaths(t *testing.T) {
	for _, path := range []string{"billing-api", "team/billing", "myApp"} {
		t.Run(path, func(t *testing.T) {
			req := moduleRequest(t, "./app")
			req.sourceOnly = true
			writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module "+path+"\ngo 1.25.0\n")
			writeTestFile(t, filepath.Join(req.WD, "app/app.go"), "package app\nimport _ \""+path+"/dep\"\n")
			writeTestFile(t, filepath.Join(req.WD, "dep/dep.go"), "package dep\n")
			graph, err := listModule(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			want, err := goList(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if len(graph.packages) != 2 || len(want) != 2 {
				t.Fatalf("unexpected package selection: %v, want %v", graph.packages, want)
			}
			for name, ref := range want {
				m := graph.packages[name]
				if m == nil || m.Dir != ref.Dir || m.DepOnly != ref.DepOnly || !slices.Equal(m.GoFiles, ref.GoFiles) || !reflect.DeepEqual(m.Module, ref.Module) {
					t.Fatalf("%s: got %+v, want %+v", name, m, ref)
				}
			}
		})
	}
	for _, path := range []string{"C", "std", "all", "net", "net/url", "unsafe", "main", "bad/../app", "example.org/app/v1"} {
		if localModulePath(path, runtime.GOROOT()) {
			t.Errorf("expected Go to resolve %q", path)
		}
	}
}

// TestDeclarationModuleFallback keeps unsupported file selection under the
// Go command, even when a local directory would appear to match.
func TestDeclarationModuleFallback(t *testing.T) {
	for _, test := range []struct {
		name, pattern, env, file, content string
	}{
		{"parent", "../...", "", "", ""},
		{"import path", "example.org/app", "", "", ""},
		{"partial wildcard", "./ap...", "", "", ""},
		{"named file", "./app.go", "", "", ""},
		{"missing directory", "./missing/...", "", "", ""},
		{"empty wildcard", "./empty/...", "", "empty/empty.md", ""},
		{"nested root", "./nested", "", "nested/go.mod", "module example.org/nested\n"},
		{"vendor", ".", "", "vendor/modules.txt", ""},
		{"nested vendor package", "./...", "", "lib/vendor/file.go", "package vendor\n"},
		{"ignored directory", "./...", "", "go.mod", "module example.org/app\ngo 1.25.0\nignore ./hidden\n"},
		{"overlapping target", "./lib", "", "go.mod", "module example.org/app\ngo 1.25.0\nrequire example.org/app/lib v0.1.0\n"},
		{"required parent", ".", "", "go.mod", "module example.org/app\ngo 1.25.0\nrequire example.org v1.0.0\n"},
		{"unpruned graph", ".", "", "go.mod", "module example.org/app\ngo 1.16\nrequire example.org/remote v1.0.0\n"},
		{"implicit unpruned graph", ".", "", "go.mod", "module example.org/app\nrequire example.org/remote v1.0.0\n"},
		{"private import", ".", "", "app.go", "package app\nimport _ \"example.org/app/lib/internal/a\"\n"},
		{"standard internal", ".", "", "app.go", "package app\nimport _ \"internal/abi\"\n"},
		{"vendored import", ".", "", "app.go", "package app\nimport _ \"example.org/app/lib/vendor/a\"\n"},
		{"future module", ".", "GOTOOLCHAIN=local", "go.mod", "module example.org/app\ngo 1.99.0\n"},
		{"bad module", ".", "", "go.mod", "not a module\n"},
		{"workspace", ".", "GOWORK=auto", "go.work", "go 1.25.0\nuse .\n"},
		{"flag", ".", "GOFLAGS=-tags=other", "", ""},
		{"malformed parallelism", ".", "GOFLAGS=-p=bogus", "", ""},
		{"missing parallelism", ".", "GOFLAGS=-p=", "", ""},
		{"zero parallelism", ".", "GOFLAGS=-p=0", "", ""},
		{"negative parallelism", ".", "GOFLAGS=-p=-4", "", ""},
		{"overflowing parallelism", ".", "GOFLAGS=-p=999999999999999999999", "", ""},
		{"different platform", ".", "GOOS=plan9", "", ""},
		{"cgo", ".", "CGO_ENABLED=1", "app.go", "package app\nimport \"C\"\n"},
		{"missing source", "./foo", "", "foo/other.txt", ""},
		{"missing import", ".", "", "app.go", "package app\nimport _ \"notapackage\"\n"},
		{"main dependency", ".", "", "cmd/main.go", "package main\nfunc main() {}\n"},
		{"invalid local import", ".", "", "app.go", "package app\nimport _ \"./other\"\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := moduleRequest(t, test.pattern)
			writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\n")
			if test.name == "main dependency" {
				writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/app/cmd\"\n")
			}
			if test.file != "" {
				writeTestFile(t, filepath.Join(req.WD, test.file), test.content)
			}
			if test.env != "" {
				req.Env = append(req.Env, test.env)
			}
			if _, err := listModule(t.Context(), req); err == nil {
				t.Fatal("unsupported request bypassed Go selection")
			}
		})
	}
}

// TestDeclarationModuleBoundary routes submodules through Go without treating
// unrelated paths that share their first few letters as external imports.
func TestDeclarationModuleBoundary(t *testing.T) {
	req := moduleRequest(t, ".")
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), `module example.org/app
go 1.25.0
require example.org/app/lib v0.1.0
replace example.org/app/lib => ./external
`)
	writeTestFile(t, filepath.Join(req.WD, "external/go.mod"), "module example.org/app/lib\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(req.WD, "external/helper/h.go"), "package helper\n")
	writeTestFile(t, filepath.Join(req.WD, "library/file.go"), "package library\n")
	writeTestFile(t, filepath.Join(req.WD, "internal/a/lib.go"), "package a\n")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), `package app
import (
	_ "example.org/app/lib/helper"
	_ "example.org/app/library"
	_ "example.org/app/internal/a"
)
`)
	graph, err := listModule(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	meta := graph.packages
	for _, name := range []string{"example.org/app", "example.org/app/library", "example.org/app/internal/a"} {
		if m := meta[name]; m == nil || !m.Module.Main || m.Export != "" {
			t.Fatalf("expected local source for %s, got %+v", name, m)
		}
	}
	if m := meta["example.org/app/lib/helper"]; m == nil || !m.DepOnly || m.Export == "" || m.Module.Replace == nil {
		t.Fatalf("unresolved module replacement: %+v", m)
	}
}

// TestDeclarationModuleSymlink leaves package aliases to the Go command.
func TestDeclarationModuleSymlink(t *testing.T) {
	req := moduleRequest(t, "./dir/lib")
	dest := t.TempDir()
	writeTestFile(t, filepath.Join(dest, "lib/lib.go"), "package lib\n")
	if err := os.Symlink(dest, filepath.Join(req.WD, "dir")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if _, err := listModule(t.Context(), req); err == nil {
		t.Fatal("walked a package with a symlinked parent")
	}
}

// TestDeclarationModuleCPU prevents go/build from silently using the host's
// feature tags for a different target CPU requested by a library caller.
func TestDeclarationModuleCPU(t *testing.T) {
	req := moduleRequest(t, ".")
	switch runtime.GOARCH {
	case "amd64":
		req.Env = append(req.Env, "GOAMD64=v3")
	case "arm64":
		req.Env = append(req.Env, "GOARM64=v8.3")
	default:
		t.Skip("no alternate CPU fixture for this architecture")
	}
	if _, err := newModuleGraph(t.Context(), req); err == nil {
		t.Fatal("ignored custom architecture tags")
	}
}

// TestDeclarationModuleStartupTags starts a fresh process because go/build
// chooses CPU and experiment tags before the caller supplies its environment.
func TestDeclarationModuleStartupTags(t *testing.T) {
	const key = "WIRE_TEST_STARTUP_TAG"
	tag := os.Getenv(key)
	if tag == "" {
		arch, feature := "amd64", "amd64.v1"
		if runtime.GOARCH == "amd64" {
			arch, feature = "arm64", "arm64.v8.0"
		}
		for _, tc := range []struct{ setting, tag string }{
			{"GOARCH=" + arch, feature},
			{"GOEXPERIMENT=fieldtrack", "goexperiment.fieldtrack"},
		} {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDeclarationModuleStartupTags$")
			cmd.Env = append(os.Environ(), tc.setting, key+"="+tc.tag)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s: %v\n%s", tc.setting, err, output)
			}
		}
		return
	}
	t.Setenv("GOEXPERIMENT", "")
	req := moduleRequest(t, ".")
	req.Env = append(req.Env, "GOARCH="+runtime.GOARCH)
	writeTestFile(t, filepath.Join(req.WD, "host.go"), "//go:build !"+tag+"\n\npackage app\n")
	writeTestFile(t, filepath.Join(req.WD, "other.go"), "//go:build "+tag+"\n\npackage app\n")
	meta, _, err := listPackages(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got := meta["example.org/app"]; got == nil || !slices.Equal(got.GoFiles, []string{filepath.Join(req.WD, "host.go")}) {
		t.Fatalf("startup tag %s leaked into selected files: %+v", tag, got)
	}
}

// TestDeclarationModuleTags checks Wire's original space-separated argument
// format and comma lists against Go's file selection.
func TestDeclarationModuleTags(t *testing.T) {
	req := moduleRequest(t, ".")
	req.Fresh = true
	var err error
	req.active, err = queryGoEnv(t.Context(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	both := filepath.Join(req.WD, "both.go")
	one := filepath.Join(req.WD, "one.go")
	writeTestFile(t, both, "//go:build wireinject && first && second\n\npackage app\n")
	writeTestFile(t, one, "//go:build wireinject && first && !second\n\npackage app\n")
	for _, tc := range []struct{ tags, want string }{
		{"first,second", both},
		{"first second", both},
		{"'first' second", both},
		{`first "second"`, both},
		{"first\tsecond", both},
		{`"first"`, one},
		{"first \u00a0second", one},
		{"first second\u3000", one},
	} {
		req.Tags = tc.tags
		bc := req.selectedContext(t.Context())
		if bc == nil || !slices.Contains(bc.BuildTags, "first") || slices.Contains(bc.BuildTags, "second") != (tc.want == both) {
			t.Errorf("tags=%q: cache validation disagrees with file selection", tc.tags)
		}
		for _, list := range []func(context.Context, goListRequest) (map[string]*packageMeta, error){runGoList, goList} {
			meta, err := list(t.Context(), req)
			if got := meta["example.org/app"]; err != nil || got == nil || !slices.Equal(got.GoFiles, []string{tc.want}) {
				t.Errorf("tags=%q: selected %+v, error %v", tc.tags, got, err)
			}
		}
	}
}

// TestDeclarationModuleCancel ensures cancellation stops queued local work.
func TestDeclarationModuleCancel(t *testing.T) {
	req := moduleRequest(t, ".")
	g, err := newModuleGraph(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.targets(req); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := g.walk(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want cancellation", err)
	}
}
