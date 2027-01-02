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

package wire

import (
	"bytes"
	"errors"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/tools/go/packages"
)

// dependencySourceFixture uses a local proxy so an external provider and
// a local consumer share the same generic type without a workspace.
func dependencySourceFixture(t *testing.T) (string, string, []string) {
	t.Helper()
	root, proxy := t.TempDir(), t.TempDir()
	writeTestModuleProxy(t, proxy, "github.com/goforj/wire", "v1.0.0", map[string]string{
		"wire.go": `package wire
func Build(...any) string { return "" }
func FieldsOf(any, ...string) any { return nil }
`,
	})
	writeTestModuleProxy(t, proxy, "example.org/dep", "v1.0.0", map[string]string{
		"metrics/metrics.go": `package metrics

/* static int count(void) { return 42; } */
import "C"
type count = C.int
func Read() int { var n count = C.count(); return int(n) }
`,
		"native/width.h": "typedef char Number;\n",
		"native/native.go": `package native

// #include "width.h"
import "C"
import "unsafe"
type number = C.Number
type Value struct { count number }
const Width = unsafe.Sizeof(Value{})
func New() [Width]byte { return [Width]byte{} }
`,
		"model/model.go": `package model

type Box[T any] struct { Item T }
type Value = Box[int]
func (Box[T]) Read() {}
`,
		"provider.go": `package service

import (
    "example.org/dep/model"
    "strconv"
)

func New() model.Value { return model.Value{Item: len(strconv.Itoa(1))} }
func Other() model.Value { return model.Value{} }
func Need(value model.Value) int { return value.Item }
func hidden() int { return 1 }
const über = 2
// commentOnly is not a declaration.
func Bad() (int, int) { return 0, 0 }
func Duplicate(n, m int) model.Value { return model.Value{} }
var Constructor = New
`,
		"service.go": `package service

import "example.org/dep/model"
type Value = model.Value
`,
	})
	writeTestSourceFile(t, filepath.Join(root, "go.mod"), `module example.org/app

go 1.25.0

require (
    github.com/goforj/wire v1.0.0
    example.org/dep v1.0.0
)
`)
	writeTestSourceFile(t, filepath.Join(root, "consumer", "consumer.go"), `package consumer
import "example.org/dep/model"
func Use(value model.Box[int]) int { value.Read(); return value.Item }
type Target struct { N int }
const hidden = 1
`)
	const src = `//go:build wireinject

package app
import (
    "github.com/goforj/wire"
    "example.org/dep"
    "example.org/app/consumer"
)
func Init() int {wire.Build(service.New, consumer.Use);return 0}
`
	injector := filepath.Join(root, "wire.go")
	writeTestSourceFile(t, injector, src)
	env := append(os.Environ(), "GOENV=off", "GOWORK=off", "GOFLAGS=", "GOSUMDB=off", "GONOPROXY=none",
		"GOMODCACHE="+tempTestCacheDir(t), "GOPROXY="+testFileURL(proxy), "WIRE_LOADER_MODE=auto", "WIRE_LOADER_ARTIFACTS=1")
	cmd := exec.CommandContext(t.Context(), "go", "mod", "download", "github.com/goforj/wire", "example.org/dep")
	cmd.Dir, cmd.Env = root, env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("populate module cache: %v\n%s", err, out)
	}
	return root, src, append(env, "GOPROXY=off")
}

// TestImportedCgoBody protects the warm path for packages whose exported
// functions use native code without exposing any C types to their callers.
func TestImportedCgoBody(t *testing.T) {
	root, _, env := dependencySourceFixture(t)
	env = append(env, "CGO_ENABLED=1", "CC=wire-no-compiler", "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_OUTPUT_CACHE=1")
	writeTestSourceFile(t, filepath.Join(root, "wire.go"), `//go:build wireinject

package app
import ("github.com/goforj/wire"; "example.org/dep/metrics")
func Init() int { wire.Build(metrics.Read); return 0 }
`)
	for i := range 2 {
		hit := false
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			hit = hit || label == "generate.output_cache=hit"
		})
		gens, errs := Generate(ctx, root, env, []string{"."}, nil)
		if len(errs) != 0 || len(gens) != 1 || len(gens[0].Errs) != 0 || !bytes.Contains(gens[0].Content, []byte("metrics.Read()")) || hit != (i == 1) {
			t.Fatalf("generation %d: hit=%v, %v, %+v", i, hit, errs, gens)
		}
	}
}

// TestImportedCgoHeader changes only a native header in the fixture's private
// module cache. Reusing the original constructor would produce invalid Go.
func TestImportedCgoHeader(t *testing.T) {
	requireCgo(t)
	root, _, env := dependencySourceFixture(t)
	env = append(env, "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_OUTPUT_CACHE=1")
	writeTestSourceFile(t, filepath.Join(root, "wire.go"), `//go:build wireinject

package app
import ("github.com/goforj/wire"; "example.org/dep/native")
func Init() [1]byte { wire.Build(native.New); return [1]byte{} }
`)
	header := filepath.Join(envValue(env, "GOMODCACHE"), "example.org", "dep@v1.0.0", "native", "width.h")
	if err := os.Chmod(header, 0o644); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-time.Hour)
	for _, number := range []string{"char", "char", "long", "char"} {
		writeTestSourceFile(t, header, "typedef "+number+" Number;\n")
		if err := os.Chtimes(header, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		gens, errs := Generate(t.Context(), root, env, []string{"."}, nil)
		if len(errs) != 0 || len(gens) != 1 {
			t.Fatalf("C type %s: %v, %+v", number, errs, gens)
		}
		gen := gens[0]
		if number == "long" {
			if len(gen.Errs) != 1 || !strings.Contains(gen.Errs[0].Error(), "no provider found for [1]byte") {
				t.Fatalf("widened C field: got errors %v, want missing [1]byte provider", gen.Errs)
			}
		} else if len(gen.Errs) != 0 || !bytes.Contains(gen.Content, []byte("native.New()")) {
			t.Fatalf("one-byte C field: %v\n%s", gen.Errs, gen.Content)
		}
	}
}

// TestCgoSelectionDuringSave introduces a second native package between
// selection and cgo. Its new header must never validate the older bindings.
func TestCgoSelectionDuringSave(t *testing.T) {
	requireCgo(t)
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	write("native.go", "package app\n/* static int number(void) { return 1; } */\nimport \"C\"\nfunc One() [1]byte { _ = C.number(); return [1]byte{} }\n")
	write("wire.go", `//go:build wireinject

package app
import "github.com/goforj/wire"
func Init() [1]byte { wire.Build(One); return [1]byte{} }
`)
	write("other/native.go", `package other
// #include "width.h"
import "C"
func New() [C.sizeof_Number]byte { return [C.sizeof_Number]byte{} }
`)
	stamp := time.Now().Add(-time.Hour)
	save := func(path, contents string) {
		t.Helper()
		write(path, contents)
		if err := os.Chtimes(filepath.Join(root, path), stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	save("other/width.h", "typedef char Number;\n")
	var lists int
	ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
		if label != "loader.discovery.golist.wall" || elapsed == 0 {
			return
		}
		lists++
		switch lists {
		case 1:
			save("wire.go", `//go:build wireinject

package app
import ("github.com/goforj/wire"; "example.com/di/other")
func Init() [1]byte { wire.Build(other.New); return [1]byte{} }
`)
		case 2:
			save("other/width.h", "typedef long Number;\n")
		}
	})
	_, _ = Generate(ctx, root, env, []string{"."}, nil)
	if lists < 2 {
		t.Fatalf("expected native selection, got %d lists", lists)
	}
	got, errs := Generate(t.Context(), root, env, []string{"."}, nil)
	if len(errs) != 0 || len(got) != 1 || len(got[0].Errs) != 1 || !strings.Contains(got[0].Errs[0].Error(), "no provider found for [1]byte") {
		t.Fatalf("reused stale native declaration: %v, %+v", errs, got)
	}
}

// TestCgoFlags keeps the compiler's macro definitions in the request key.
func TestCgoFlags(t *testing.T) {
	requireCgo(t)
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	write("native.go", `package app
import "C"
func New() [C.WIRE_WIDTH]byte { return [C.WIRE_WIDTH]byte{} }
`)
	write("wire.go", `//go:build wireinject

package app
import "github.com/goforj/wire"
func Init() [3]byte { wire.Build(New); return [3]byte{} }
`)
	for _, width := range []string{"3", "4", "3"} {
		got, errs := Generate(t.Context(), root, append(env, "CGO_CFLAGS=-DWIRE_WIDTH="+width), []string{"."}, nil)
		if len(errs) != 0 || len(got) != 1 {
			t.Fatalf("width %s: %v, %+v", width, errs, got)
		}
		if width == "4" {
			if len(got[0].Errs) != 1 || !strings.Contains(got[0].Errs[0].Error(), "no provider found for [3]byte") {
				t.Fatalf("changed flags: %+v", got)
			}
		} else if len(got[0].Errs) != 0 || !bytes.Contains(got[0].Content, []byte("New()")) {
			t.Fatalf("restored flags: %+v", got)
		}
	}
}

// TestImportedProviderSource checks that saved declarations can recover
// initializer expressions and exact columns for invalid provider signatures.
func TestImportedProviderSource(t *testing.T) {
	root, src, env := dependencySourceFixture(t)
	env = append(env, "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_OUTPUT_CACHE=1")
	for _, tc := range []struct{ name, want string }{
		{"New", ""},
		{"Bad", "provider.go:14:6: wrong signature for provider Bad"},
		{"Duplicate", "provider.go:15:6: provider has multiple parameters of type int"},
		{"Constructor", ""},
	} {
		writeTestSourceFile(t, filepath.Join(root, "wire.go"), strings.Replace(src, "service.New", "service."+tc.name, 1))
		gens, errs := Generate(t.Context(), root, env, []string{"."}, nil)
		if len(errs) != 0 || len(gens) != 1 {
			t.Fatalf("%s: %v, %+v", tc.name, errs, gens)
		}
		_, show := Load(t.Context(), root, env, "", []string{"."})
		for _, errs := range [][]error{gens[0].Errs, Check(t.Context(), root, env, "", []string{"."}), show} {
			if tc.want == "" {
				if len(errs) != 0 || !bytes.Contains(gens[0].Content, []byte("service.New(")) {
					t.Fatalf("%s: %v\n%s", tc.name, errs, gens[0].Content)
				}
			} else if len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.want) {
				t.Fatalf("%s: %v, want %s", tc.name, errs, tc.want)
			}
		}
	}
}

// TestGenerateFromDependencySource runs generation against real downloaded
// modules. A fresh Go build cache makes an accidental compiler request visible.
func TestGenerateFromDependencySource(t *testing.T) {
	root, src, env := dependencySourceFixture(t)
	injector := filepath.Join(root, "wire.go")
	buildCache, wireCache := t.TempDir(), t.TempDir()
	env = append(env, "GOCACHE="+buildCache, "WIRE_CACHE_DIR="+wireCache)
	run := func(cache, provider string, hit bool) []byte {
		t.Helper()
		var source, cached, listed bool
		ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
			source = source || label == "generate.loader=declarations"
			cached = cached || label == "generate.output_cache=hit"
			listed = listed || label == "loader.declarations.golist.wall" || label == "loader.discovery.golist.wall" && elapsed > 0
		})
		gens, errs := Generate(ctx, root, append(env, "WIRE_OUTPUT_CACHE="+cache), []string{"."}, nil)
		if len(errs) > 0 || len(gens) != 1 || len(gens[0].Errs) > 0 {
			t.Fatalf("generation: %v, %+v", errs, gens)
		}
		if cached != hit || source == hit || listed || !bytes.Contains(gens[0].Content, []byte("service."+provider+"(")) {
			t.Fatalf("hit=%v, source=%v, listed=%v\n%s", cached, source, listed, gens[0].Content)
		}
		return gens[0].Content
	}
	want := run("0", "New", false)
	if entries, err := os.ReadDir(wireCache); err != nil || len(entries) > 0 {
		t.Fatalf("cache opt-out: %v, %v", entries, err)
	}
	if !bytes.Equal(want, run("1", "New", false)) || !bytes.Equal(want, run("1", "New", true)) {
		t.Fatal("inconsistent generated injector")
	}
	testEditedInjectorDiagnostics(t, root, env, injector, src)
	writeTestSourceFile(t, injector, src)
	if !bytes.Equal(want, run("1", "New", true)) {
		t.Fatal("a failed edit replaced the last successful injector")
	}
	writeTestSourceFile(t, injector, strings.Replace(src, "service.New", "service.Other", 1))
	if !bytes.Equal(run("1", "Other", false), run("0", "Other", false)) {
		t.Fatal("cached declarations changed the result")
	}
	if entries, err := os.ReadDir(buildCache); err != nil || len(entries) > 0 {
		t.Fatalf("generation populated the Go build cache: %d entries, %v", len(entries), err)
	}
}

// TestNestedModuleImport checks a module split before and after a local
// package starts competing with a downloaded submodule.
func TestNestedModuleImport(t *testing.T) {
	root, src, env := dependencySourceFixture(t)
	env = append(env, "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_OUTPUT_CACHE=1")
	writeTestSourceFile(t, filepath.Join(root, "go.mod"), `module example.org
go 1.25.0
require github.com/goforj/wire v1.0.0
require example.org/dep v1.0.0
`)
	writeTestSourceFile(t, filepath.Join(root, "wire.go"), strings.Replace(src, "example.org/app/consumer", "example.org/consumer", 1))
	checkDeclarationEdit(t, root, env, ".", "Init", "", "")
	writeTestSourceFile(t, filepath.Join(root, "dep/provider.go"), "package service\n")
	checkDeclarationEdit(t, root, env, ".", "Init", "", "could not import example.org/dep")
	// A separate go.mod excludes the local directory from the parent again.
	writeTestSourceFile(t, filepath.Join(root, "dep/go.mod"), "module example.org/dep\ngo 1.25.0\n")
	checkDeclarationEdit(t, root, env, ".", "Init", "", "")
}

// TestGOPATHVendorChange exercises a stale initializer that still compiles
// after vendoring adds a field to a struct populated with wire.Struct.
func TestGOPATHVendorChange(t *testing.T) {
	gopath := t.TempDir()
	root := filepath.Join(gopath, "src/example.org/app")
	env := append(os.Environ(), "GO111MODULE=off", "GOPATH="+gopath, "GOENV=off", "GOWORK=off", "GOFLAGS=",
		"WIRE_CACHE_DIR="+t.TempDir(), "WIRE_OUTPUT_CACHE=1", "WIRE_LOADER_MODE=auto")
	markers, err := os.ReadFile("../../wire.go")
	if err != nil {
		t.Fatal(err)
	}
	writeTestSourceFile(t, filepath.Join(gopath, "src/github.com/goforj/wire/wire.go"), string(markers))
	writeTestSourceFile(t, filepath.Join(gopath, "src/example.org/dep/dep.go"), "package dep\ntype View struct{ Name string }\n")
	writeTestSourceFile(t, filepath.Join(root, "wire.go"), `//go:build wireinject

package app
import (
	"example.org/dep"
	"github.com/goforj/wire"
)
// Build should populate every field of the selected View.
func Build(name string, timeout int) dep.View {
	wire.Build(wire.Struct(new(dep.View), "*"))
	return dep.View{}
}
`)
	generate := func() {
		t.Helper()
		gens, errs := Generate(t.Context(), root, env, []string{"."}, nil)
		if len(errs) != 0 || len(gens) != 1 || len(gens[0].Errs) != 0 {
			t.Fatalf("generation: %v, %+v", errs, gens)
		}
		if err := gens[0].Commit(); err != nil {
			t.Fatal(err)
		}
	}
	generate()
	generate()
	writeTestSourceFile(t, filepath.Join(root, "vendor/example.org/dep/dep.go"), "package dep\ntype View struct{ Name string; Timeout int }\n")
	generate()
	writeTestSourceFile(t, filepath.Join(root, "app_test.go"), `package app
import "testing"
// TestTimeout detects a silently omitted field in generated code.
func TestTimeout(t *testing.T) {
	if got := Build("example", 42).Timeout; got != 42 {
		t.Fatalf("got %d, want 42", got)
	}
}
`)
	cmd := exec.CommandContext(t.Context(), "go", "test", "-count=1", ".")
	cmd.Dir, cmd.Env = root, env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("vendored injector: %v\n%s", err, out)
	}
}

// TestFirstInjectorError checks that a failed first run can reuse imports
// without hiding later diagnostics or changing the repaired injector.
func TestFirstInjectorError(t *testing.T) {
	root, src, env := dependencySourceFixture(t)
	missing := strings.Replace(src, "consumer.Use", "Finish", 1) + `type Missing struct{}
func Finish(value service.Value, m Missing) int { return consumer.Use(value) }
`
	for _, tc := range []struct{ name, source, want string }{
		{"provider", missing, "no provider found for example.org/app.Missing"},
		{"body", strings.Replace(src, "return 0", `return "wrong"`, 1), "cannot use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := append(env, "GOCACHE="+t.TempDir(), "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_OUTPUT_CACHE=1")
			injector := filepath.Join(root, "wire.go")
			writeTestSourceFile(t, injector, tc.source)
			checkDeclarationEdit(t, root, env, ".", "Init", "", tc.want)
			checkDeclarationEdit(t, root, env, ".", "Init", "1", tc.want)
			writeTestSourceFile(t, injector, strings.ReplaceAll(missing, "Missing", "Another"))
			checkDeclarationEdit(t, root, env, ".", "Init", "1", "no provider found for example.org/app.Another")
			writeTestSourceFile(t, injector, src)
			checkDeclarationEdit(t, root, env, ".", "Init", "1", "")
		})
	}
}

// TestGeneratePrivateSelector keeps typos and inaccessible names distinct
// without requesting compiler exports, even after reusing checked declarations.
func TestGeneratePrivateSelector(t *testing.T) {
	root, src, env := dependencySourceFixture(t)
	buildCache := t.TempDir()
	env = append(env, "GOCACHE="+buildCache, "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_OUTPUT_CACHE=1")
	gens, errs := Generate(t.Context(), root, env, []string{"."}, nil)
	if len(errs) > 0 || len(gens) != 1 || len(gens[0].Errs) > 0 {
		t.Fatalf("initial generation: %v, %+v", errs, gens)
	}
	for _, tc := range []struct {
		expr string
		want []string
	}{
		{"consumer.hidden", []string{"name hidden not exported by package consumer"}},
		{"service.hidden", []string{"name hidden not exported by package service"}},
		{"service.über", []string{"name über not exported by package service"}},
		{"service.Unknown", []string{"undefined: service.Unknown"}},
		{"service.new", []string{"undefined: service.new (but have New)"}},
		{"service.commentOnly", []string{"undefined: service.commentOnly"}},
		{"service.missing\nvar _ = service.hidden\nvar _ = consumer.hidden", []string{
			"undefined: service.missing",
			"name hidden not exported by package service",
			"name hidden not exported by package consumer",
		}},
	} {
		writeTestSourceFile(t, filepath.Join(root, "wire.go"), src+"var _ = "+tc.expr+"\n")
		for _, cache := range []string{"1", "1", "0"} {
			var fallback bool
			ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
				fallback = fallback || label == "generate.load" || strings.HasSuffix(label, ".golist.wall") && elapsed > 0
			})
			gens, errs := Generate(ctx, root, append(env, "WIRE_OUTPUT_CACHE="+cache), []string{"."}, nil)
			if fallback || len(gens) != 0 || len(errs) != len(tc.want) {
				t.Fatalf("%s, cache=%s: fallback=%t, got %v, %+v, want %q", tc.expr, cache, fallback, errs, gens, tc.want)
			}
			for i, want := range tc.want {
				if !strings.Contains(errs[i].Error(), want) {
					t.Fatalf("%s, cache=%s: got %v, want %q", tc.expr, cache, errs[i], want)
				}
			}
		}
	}
	if entries, err := os.ReadDir(buildCache); err != nil || len(entries) > 0 {
		t.Fatalf("diagnostics populated the Go build cache: %d entries, %v", len(entries), err)
	}
}

// TestCheckAndShowFromSource keeps invalid input on the same path as a
// successful check, even when diagnostics refer to private imported names.
func TestCheckAndShowFromSource(t *testing.T) {
	root, src, env := dependencySourceFixture(t)
	buildCache := t.TempDir()
	env = append(env, "GOCACHE="+buildCache, "WIRE_CACHE_DIR="+t.TempDir())
	for _, tc := range []struct{ extra, want string }{
		{"", ""},
		{"var _ = service.hidden", "name hidden not exported by package service"},
		{"var _ = service.Missing", "undefined: service.Missing"},
		{"func Broken() int { return false }", "cannot use false"},
		{"", ""},
	} {
		writeTestSourceFile(t, filepath.Join(root, "wire.go"), src+tc.extra+"\n")
		for _, show := range []bool{false, true} {
			var source, legacy bool
			ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
				source = source || label == "load.packages.backend=declarations"
				legacy = legacy || label == "load.packages.load"
			})
			var errs []error
			if show {
				_, errs = Load(ctx, root, env, "", []string{"."})
			} else {
				errs = Check(ctx, root, env, "", []string{"."})
			}
			if !source || legacy || tc.want == "" && len(errs) != 0 || tc.want != "" && (len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.want)) {
				t.Fatalf("show=%t source=%t legacy=%t: got %v, want %q", show, source, legacy, errs, tc.want)
			}
		}
	}
	if files, err := os.ReadDir(buildCache); err != nil || len(files) != 0 {
		t.Fatalf("check or show populated Go's build cache: %v, %v", files, err)
	}
}

// requireCgo skips native layout checks when the selected toolchain disables cgo.
func requireCgo(t *testing.T) {
	t.Helper()
	enabled, err := exec.CommandContext(t.Context(), "go", "env", "CGO_ENABLED").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(enabled)) != "1" {
		t.Skip("cgo is disabled")
	}
}

// TestCgoInjectorDirectory keeps wire_gen.go next to the injector when Go
// supplies additional type-checking files from its build cache.
func TestCgoInjectorDirectory(t *testing.T) {
	requireCgo(t)
	root, write := declarationFixture(t)
	write("native.go", "package app\n/* static int value(void) { return 7; } */\nimport \"C\"\nfunc Number() int { return int(C.value()) }\n")
	write("wire.go", "//go:build wireinject\n\npackage app\nimport \"github.com/goforj/wire\"\nfunc Init() int { wire.Build(Number); return 0 }\n")
	env := declarationCacheEnv(t)
	for i := range 2 {
		var source, cached bool
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			source = source || label == "generate.loader=declarations"
			cached = cached || label == "generate.output_cache=hit"
		})
		gens, errs := Generate(ctx, root, env, []string{"."}, nil)
		if len(errs) != 0 || len(gens) != 1 || len(gens[0].Errs) != 0 || source == cached || i == 0 && cached ||
			gens[0].OutputPath != filepath.Join(root, "wire_gen.go") || !bytes.Contains(gens[0].Content, []byte("Number()")) {
			t.Fatalf("native injector: source=%v cached=%v errors=%v results=%+v", source, cached, errs, gens)
		}
	}
}

// TestMayDeclare prevents an unavailable source file from hiding a private declaration.
func TestMayDeclare(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "service.go")
	writeTestSourceFile(t, file, "package service\nconst hidden = 1\n")
	for _, pkg := range []*packages.Package{nil, {}, {GoFiles: []string{filepath.Join(dir, "removed.go")}}} {
		if !mayDeclare(pkg, "missing") {
			t.Fatalf("ruled out a name without its source: %+v", pkg)
		}
	}
	pkg := &packages.Package{GoFiles: []string{file}}
	if mayDeclare(pkg, "missing") || !mayDeclare(pkg, "hidden") {
		t.Fatal("private name detection disagreed with the source")
	}
}

// testEditedInjectorDiagnostics requires source columns even for a local
// provider whose type came from the saved declaration bundle.
func testEditedInjectorDiagnostics(t *testing.T, root string, env []string, injector, src string) {
	t.Helper()
	run := func(source string) ([]GenerateResult, []error) {
		t.Helper()
		writeTestSourceFile(t, injector, source)
		var diagnosed, fallback bool
		ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
			diagnosed = diagnosed || label == "generate.diagnostics=declarations"
			fallback = fallback || label == "generate.load" || label == "loader.discovery.golist.wall" && elapsed > 0
		})
		gens, errs := Generate(ctx, root, append(env, "WIRE_OUTPUT_CACHE=1"), []string{"."}, nil)
		if !diagnosed || fallback {
			t.Fatalf("diagnosed=%v fallback=%v, errors %v, results %+v", diagnosed, fallback, errs, gens)
		}
		return gens, errs
	}
	bad := strings.Replace(src, "return 0", `return "wrong"`, 1)
	gens, errs := run(bad)
	if len(gens) > 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), "wire.go:9:63: cannot use") {
		t.Fatalf("body errors: %v, %+v", errs, gens)
	}
	alias := src + "var _ service.Value = 123\n"
	gens, errs = run(alias)
	if len(gens) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), "wire.go:10:23: cannot use 123") {
		t.Fatalf("alias errors: %v, %+v", errs, gens)
	}
	for _, tc := range []struct {
		providers, extra string
		cycle            bool
		positions        []string
	}{
		{"service.New, service.Other, consumer.Use", "", false, []string{"provider.go:8:6", "provider.go:9:6"}},
		{`service.New, consumer.Use, wire.FieldsOf(new(consumer.Target), "N")`, "", false, []string{"consumer.go:3:6", "consumer.go:4:22"}},
		{"Make, consumer.Use", "func Make(n int) service.Value { return service.New() }\n", true, []string{"wire.go:10:6", "consumer.go:3:6"}},
		{`Make, wire.FieldsOf(new(consumer.Target), "N")`, "func Make(n int) consumer.Target { return consumer.Target{} }\nvar _ = service.New\n", true, []string{"wire.go:10:6", "consumer.go:4:22"}},
	} {
		source := strings.Replace(src, "service.New, consumer.Use", tc.providers, 1) + tc.extra
		for range 2 {
			results, errs := run(source)
			if len(errs) != 0 || len(results) != 1 || len(results[0].Errs) != 1 || len(results[0].Content) != 0 {
				t.Fatalf("invalid graph: %v, %+v", errs, results)
			}
			var graph *GraphError
			if !errors.As(results[0].Errs[0], &graph) || graph.Cycle != tc.cycle || len(graph.Steps) != len(tc.positions) {
				t.Fatalf("unexpected diagnostic: %v", results[0].Errs)
			}
			for _, pos := range tc.positions {
				if !slices.ContainsFunc(graph.Steps, func(step GraphStep) bool { return strings.HasSuffix(step.Position, pos) }) {
					t.Fatalf("missing %q in %v", pos, graph.Steps)
				}
			}
		}
	}
	for range 2 {
		conflict := src + "type Local consumer.Target\nfunc (Local) N() {}\n"
		gens, errs = run(conflict)
		if len(gens) != 0 || len(errs) != 2 || !strings.Contains(errs[1].Error(), "consumer.go:4:22:") {
			t.Fatalf("imported field position: %v, %+v", errs, gens)
		}
		for _, tc := range []struct{ provider, keep, location string }{
			{"consumer.Use", "service.New", "consumer.go:3:6"},
			{"service.Need", "consumer.Use", "provider.go:10:6"},
		} {
			missing := strings.Replace(src, "service.New, consumer.Use", tc.provider, 1) + "var _ = " + tc.keep + "\n"
			gens, errs = run(missing)
			if len(errs) != 0 || len(gens) != 1 || len(gens[0].Errs) != 1 || len(gens[0].Content) != 0 {
				t.Fatalf("missing provider: %v, %+v", errs, gens)
			}
			var issue *MissingProviderError
			if !errors.As(gens[0].Errs[0], &issue) || len(issue.Chain) != 1 {
				t.Fatalf("missing dependency chain: %+v", issue)
			}
			step := issue.Chain[0]
			if !strings.HasSuffix(step.Position, tc.location) || !strings.Contains(step.Source, tc.location) {
				t.Fatalf("%s position: %+v", tc.provider, step)
			}
		}
	}
}

// TestDiagnosticSources keeps recoverable locations alongside unrelated errors.
func TestDiagnosticSources(t *testing.T) {
	issue := &MissingProviderError{providerPositions: providerPositions{"service", "service"}}
	graph := &GraphError{providerPositions: providerPositions{"consumer", "service"}}
	if paths := diagnosticSources([]error{issue, graph, errors.New("unrelated failure")}); len(paths) != 2 || !paths["service"] || !paths["consumer"] {
		t.Fatalf("source request: %v", paths)
	}
	unknown := new(GraphError)
	unknown.providerPosition(nil, token.Position{})
	if len(diagnosticSources([]error{unknown})) != 0 {
		t.Fatal("accepted an unknown provider package")
	}
	if len(diagnosticSources(nil)) != 0 {
		t.Fatal("accepted an empty target")
	}
}
