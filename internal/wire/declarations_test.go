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
	"context"
	"encoding/json"
	"fmt"
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// declarationFixture isolates module selection and writes only the files used
// by the injector under test.
func declarationFixture(t *testing.T) (string, func(string, string)) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := importBenchRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, src string) {
		t.Helper()
		file := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(src), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", fmt.Sprintf("module example.com/di\n\ngo 1.25.0\nrequire github.com/goforj/wire v0.0.0\nreplace github.com/goforj/wire => %s\n", filepath.ToSlash(repo)))
	return root, write
}

// requireLoadFailure checks that every entry point stops before using the
// same invalid graph and reports the underlying cause.
func requireLoadFailure(t *testing.T, root string, env []string, want string) {
	t.Helper()
	patterns := []string{"."}
	out, gen := Generate(t.Context(), root, env, patterns, nil)
	if len(out) != 0 {
		t.Fatalf("Generate returned %d results despite %q", len(out), want)
	}
	_, show := Load(t.Context(), root, env, "", patterns)
	for name, errs := range map[string][]error{
		"Generate": gen,
		"Load":     show,
		"Check":    Check(t.Context(), root, env, "", patterns),
	} {
		if !strings.Contains(fmt.Sprint(errs), want) {
			t.Fatalf("%s errors = %v, want %q", name, errs, want)
		}
	}
}

// TestMissingGeneratedImport checks both import positions and ensures that a
// cached success stops working when the generated package disappears again.
func TestMissingGeneratedImport(t *testing.T) {
	for _, mode := range []string{"auto", "custom", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			root, write := declarationFixture(t)
			env := append(declarationCacheEnv(t), "GOPROXY=off", "WIRE_LOADER_MODE="+mode)
			const injector = `//go:build wireinject

package app
import ("example.com/di/dep"; "github.com/goforj/wire")
func Init() int { wire.Build(dep.New); return 0 }
`
			write("wire.go", injector)
			write("dep/dep.go", `package dep
import "example.com/di/api"
func New() int { return api.Port }
`)
			const hint = "run its generator before Wire"
			requireLoadFailure(t, root, env, hint)
			write("api/api.go", "package api\nconst Port = 80\n")
			for range 2 {
				got, errs := Generate(t.Context(), root, env, []string{"."}, nil)
				if len(errs) != 0 || len(got) != 1 || !bytes.Contains(got[0].Content, []byte("dep.New()")) {
					t.Fatalf("generation after creating api: %+v, %v", got, errs)
				}
			}
			if err := os.RemoveAll(filepath.Join(root, "api")); err != nil {
				t.Fatal(err)
			}
			_, errs := Generate(t.Context(), root, env, []string{"."}, nil)
			if msg := fmt.Sprint(errs); !strings.Contains(msg, hint) || !strings.Contains(msg, "dep.go:2:") || strings.Contains(msg, "go get") {
				t.Fatalf("missing package after cache hit: %v", errs)
			}
			write("dep/dep.go", "package dep\nfunc New() int { return 42 }\n")
			write("wire.go", strings.Replace(injector, "import (", `import (_ "example.com/di/api"; `, 1))
			requireLoadFailure(t, root, append(env, "GOFLAGS=-mod=readonly"), hint)
		})
	}
}

// TestGenerateBeforeAssets covers projects that register generated assets
// for their side effects after Wire has already generated the injector.
func TestGenerateBeforeAssets(t *testing.T) {
	for _, mode := range []string{"auto", "custom", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			root, write := declarationFixture(t)
			env := append(declarationCacheEnv(t), "GOPROXY=off", "WIRE_LOADER_MODE="+mode)
			write("wire.go", `//go:build wireinject

package app
import ("example.com/di/dep"; "github.com/goforj/wire")
func Init() int { wire.Build(dep.New); return 0 }
`)
			write("dep/dep.go", `package dep
import _ "example.com/di/assets"
func New() int { return 42 }
`)
			generate := func() []byte {
				t.Helper()
				got, errs := Generate(t.Context(), root, env, []string{"."}, nil)
				if len(errs) != 0 || len(got) != 1 || !bytes.Contains(got[0].Content, []byte("dep.New()")) {
					t.Fatalf("generation: %v, %+v", errs, got)
				}
				return got[0].Content
			}
			first := generate()
			const hint = "run its generator before Wire"
			if errs := Check(t.Context(), root, env, "", []string{"."}); !strings.Contains(fmt.Sprint(errs), hint) {
				t.Fatalf("check lost the missing package: %v", errs)
			}
			if _, errs := Load(t.Context(), root, env, "", []string{"."}); !strings.Contains(fmt.Sprint(errs), hint) {
				t.Fatalf("show lost the missing package: %v", errs)
			}
			if _, errs := Generate(t.Context(), root, env, []string{"./..."}, nil); !strings.Contains(fmt.Sprint(errs), hint) {
				t.Fatalf("requested package lost its diagnostic: %v", errs)
			}
			write("assets/assets.go", "package assets\n")
			for range 2 {
				if !bytes.Equal(generate(), first) {
					t.Fatal("registering assets changed the injector")
				}
			}
			write("assets/assets.go", "package assets\ntype Invalid missing\n")
			requireLoadFailure(t, root, env, "undefined: missing")
			if err := os.RemoveAll(filepath.Join(root, "assets")); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(generate(), first) {
				t.Fatal("removing assets changed the injector")
			}
			write("dep/schema.go", "package dep\ntype Key unknown\n")
			if _, errs := Generate(t.Context(), root, env, []string{"."}, nil); !strings.Contains(fmt.Sprint(errs), "undefined: unknown") {
				t.Fatalf("blank import hid a declaration error: %v", errs)
			}
			write("dep/schema.go", `package dep
import schema "example.com/di/assets"
type Key [schema.Size]byte
`)
			requireLoadFailure(t, root, env, hint)
		})
	}
}

// TestGoogleBindConvention uses a downloaded marker package so reading only
// exported declarations would lose the distinction between the two versions.
func TestGoogleBindConvention(t *testing.T) {
	root, write := declarationFixture(t)
	proxy := t.TempDir()
	const marker = `package wire
type ProviderSet struct{}
func NewSet(...any) ProviderSet { return ProviderSet{} }
func Build(...any) string { return "" }
func Bind(any, any) any { return nil }
`
	const injector = `//go:build wireinject

package app
import . "github.com/google/wire"
type Service struct{}
func (*Service) Serve() {}
type Server interface { Serve() }
func New() *Service { return &Service{} }
func Init() Server { Build(New, Bind(new(Server), new(Service))); return nil }
`
	env := append(declarationCacheEnv(t), "GOSUMDB=off", "GONOPROXY=none",
		"GOMODCACHE="+tempTestCacheDir(t), "GOPROXY="+testFileURL(proxy))
	for _, version := range []string{"v0.2.0", "v0.7.0"} {
		src := marker
		if version == "v0.7.0" {
			src += "const bindToUsePointer = true\n"
		}
		writeTestModuleProxy(t, proxy, "github.com/google/wire", version, map[string]string{"wire.go": src})
		write("go.mod", "module example.com/di\n\ngo 1.25.0\nrequire github.com/google/wire "+version+"\n")
		cmd := exec.CommandContext(t.Context(), "go", "mod", "download", "github.com/google/wire")
		cmd.Dir, cmd.Env = root, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("populate module cache: %v\n%s", err, out)
		}
		for _, mode := range []string{"auto", "custom", "fallback"} {
			t.Run(version+"/"+mode, func(t *testing.T) {
				env := append(env, "GOPROXY=off", "WIRE_LOADER_MODE="+mode)
				const sets = `//go:build wireinject

package app
import "github.com/google/wire"
type Service struct{}
func (Service) Serve() {}
type Server interface { Serve() }
func NewValue() Service { return Service{} }
func NewPointer() *Service { return &Service{} }
var Set = wire.NewSet(NewValue, NewPointer)
func Init() Server { wire.Build(Set, wire.Bind(new(Server), new(Service))); return nil }
`
				legacy, both := "does not implement", "NewValue()"
				if version == "v0.2.0" {
					legacy, both = "New()", "NewPointer()"
				}
				for _, tc := range []struct{ src, want string }{
					{injector, legacy},
					{strings.Replace(injector, "new(Service)", "new(*Service)", 1), "New()"},
					{sets, both},
					{strings.Replace(sets, "NewValue, NewPointer", "NewValue", 1), "NewValue()"},
				} {
					write("wire.go", tc.src)
					for range 2 {
						got, errs := Generate(t.Context(), root, env, []string{"."}, nil)
						if len(errs) != 0 || len(got) != 1 {
							t.Fatalf("want %s: %+v, %v", tc.want, got, errs)
						}
						if tc.want == "does not implement" {
							if !strings.Contains(fmt.Sprint(got[0].Errs), tc.want) || len(got[0].Content) != 0 {
								t.Fatalf("invalid modern binding accepted: %+v", got)
							}
						} else if len(got[0].Errs) != 0 || !bytes.Contains(got[0].Content, []byte(":= "+tc.want)) {
							t.Fatalf("want %s, got %s, %v", tc.want, got[0].Content, got[0].Errs)
						}
					}
				}
			})
		}
	}
}

// TestOverlaySelection prevents a successful build with the provider from
// disk when Go actually selected the injector in an overlay.
func TestOverlaySelection(t *testing.T) {
	root, write := declarationFixture(t)
	const src = `//go:build wireinject

package app
import "github.com/goforj/wire"
func Init() int { wire.Build(Original); return 0 }
`
	write("wire.go", src)
	write("app.go", "package app\nfunc Original() int { return 1 }\nfunc Alternate() int { return 2 }\n")
	write("replacement.txt", strings.Replace(src, "Original", "Alternate", 1))
	data, err := json.Marshal(map[string]map[string]string{"Replace": {
		filepath.Join(root, "wire.go"): filepath.Join(root, "replacement.txt"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	write("overlay.json", string(data))
	write("goenv", "GOFLAGS=-overlay=overlay.json\n")
	env := declarationCacheEnv(t)
	patterns := []string{"."}
	check := func() {
		t.Helper()
		got, errs := Generate(t.Context(), root, env, patterns, nil)
		if len(errs) != 0 || len(got) != 1 || !bytes.Contains(got[0].Content, []byte("Original()")) {
			t.Fatalf("ordinary generation: %v, %+v", errs, got)
		}
	}
	check()
	for _, settings := range [][]string{
		{"GOFLAGS=-overlay=overlay.json"},
		{"GOFLAGS='--overlay=overlay.json'", "WIRE_OUTPUT_CACHE=0"},
		{"GOENV=" + filepath.Join(root, "goenv")},
		{"GOFLAGS=-overlay=overlay.json", "WIRE_LOADER_MODE=custom"},
		{"GOFLAGS=-overlay=overlay.json", "WIRE_LOADER_MODE=fallback"},
	} {
		requireLoadFailure(t, root, append(env, settings...), "-overlay")
	}
	check()
}

// TestInvalidDependencyTypes checks the targeted command, where errors in
// dependencies used to leave unrelated anonymous structs looking identical.
func TestInvalidDependencyTypes(t *testing.T) {
	root, write := declarationFixture(t)
	write("wire.go", `//go:build wireinject

package app
import (
	"example.com/di/dep"
	"github.com/goforj/wire"
)
func Init(in struct{ Data [3]byte }) dep.Output {
	wire.Build(dep.MakeFour, dep.Wrap, wire.Struct(new(dep.Output), "*"))
	return dep.Output{}
}
`)
	const src = `package dep
var Three = [3]int{}
var Four = [4]int{}
type Output struct { One struct{ Data [len(Three)]byte }; Two int }
func MakeFour() struct{ Data [len(Four)]byte } { return struct{ Data [4]byte }{} }
func Wrap(in struct{ Data [len(Four)]byte }) int { return len(in.Data) }
`
	env := declarationCacheEnv(t)
	patterns := []string{"."}
	check := func() {
		t.Helper()
		write("dep/dep.go", src)
		got, errs := Generate(t.Context(), root, env, patterns, nil)
		if len(errs) != 0 || len(got) != 1 || !bytes.Contains(got[0].Content, []byte("One: in,")) {
			t.Fatalf("valid dependency: %v, %+v", errs, got)
		}
	}
	check()
	for _, bad := range []string{
		strings.NewReplacer("[3]int{}", "missingThree", "[4]int{}", "missingFour").Replace(src),
		src + "func Broken(\n",
	} {
		write("dep/dep.go", bad)
		for _, setting := range []string{"WIRE_OUTPUT_CACHE=1", "WIRE_OUTPUT_CACHE=0", "WIRE_LOADER_MODE=custom", "WIRE_LOADER_MODE=fallback"} {
			requireLoadFailure(t, root, append(env, setting), "dep.go:")
		}
		check()
	}
	// A provider body can be unfinished during a targeted generation. Asking
	// Wire to check that package explicitly must still report the same error.
	write("dep/dep.go", strings.Replace(src, "return len(in.Data)", "return unfinished", 1)+
		"var Other = func() int { return incomplete }\n")
	for _, mode := range []string{"auto", "custom", "fallback"} {
		active := append(env, "WIRE_LOADER_MODE="+mode, "WIRE_OUTPUT_CACHE=0")
		got, errs := Generate(t.Context(), root, active, patterns, nil)
		if len(errs) != 0 || len(got) != 1 || !bytes.Contains(got[0].Content, []byte("One: in,")) {
			t.Fatalf("%s: usable provider signature rejected: %v", mode, errs)
		}
		errs = Check(t.Context(), root, active, "", []string{"./..."})
		for _, name := range []string{"unfinished", "incomplete"} {
			if !strings.Contains(fmt.Sprint(errs), "undefined: "+name) {
				t.Fatalf("%s: missing provider body diagnostic for %s: %v", mode, name, errs)
			}
		}
	}
}

// TestUnfinishedDependencyOutput lets a targeted run reuse generated bytes
// while ensuring the first edit cannot borrow incomplete dependency types.
func TestUnfinishedDependencyOutput(t *testing.T) {
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	const injector = `//go:build wireinject

package app
import ("example.com/di/dep"; "github.com/goforj/wire")
func Init() int { wire.Build(dep.New); return 0 }
`
	write("wire.go", injector)
	write("dep/dep.go", "package dep\nfunc New() int { return unfinished }\n")
	run := func(hit bool) {
		t.Helper()
		var cached bool
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			cached = cached || label == "generate.output_cache=hit"
		})
		got, errs := Generate(ctx, root, env, []string{"."}, nil)
		if cached != hit || len(errs) != 0 || len(got) != 1 || len(got[0].Errs) != 0 || !bytes.Contains(got[0].Content, []byte("dep.New()")) {
			t.Fatalf("cached=%t, want %t, errors %v, output %+v", cached, hit, errs, got)
		}
	}
	run(false)
	run(true)
	if errs := Check(t.Context(), root, env, "", []string{"./..."}); !strings.Contains(fmt.Sprint(errs), "undefined: unfinished") {
		t.Fatalf("explicit provider check lost its diagnostic: %v", errs)
	}
	write("dep/dep.go", "package dep\nfunc New() missing { return unfinished }\n")
	requireLoadFailure(t, root, env, "undefined: missing")
	write("dep/dep.go", "package dep\nfunc New() int { return 7 }\n")
	run(false)
	run(true)
}

// TestDependencyBuildErrors keeps a valid injector from hiding a build
// error in the provider's package, even after a successful cached run.
func TestDependencyBuildErrors(t *testing.T) {
	root, write := declarationFixture(t)
	write("wire.go", `//go:build wireinject

package app
import (
	"example.com/di/dep"
	"github.com/goforj/wire"
)
func Init() int { wire.Build(dep.New); return 0 }
`)
	write("outer/internal/impl/value.go", "package impl\nconst Value = 42\n")
	for _, mode := range []string{"auto", "custom", "fallback"} {
		env := append(declarationCacheEnv(t), "WIRE_LOADER_MODE="+mode)
		write("dep/dep.go", "package dep\nfunc New() int { return 42 }\n")
		if _, errs := Generate(t.Context(), root, env, []string{"."}, nil); len(errs) != 0 {
			t.Fatalf("%s: %v", mode, errs)
		}
		write("dep/dep.go", `package dep
import "example.com/di/outer/internal/impl"
func New() int { return impl.Value }
`)
		requireLoadFailure(t, root, env, "use of internal package")
		if version.Compare(runtime.Version(), "go1.27") >= 0 {
			const dep = `package dep
type Value struct{}
func (Value) Map[T any](x T) T { return x }
func New() int { return Value{}.Map(42) }
`
			write("dep/dep.go", dep)
			requireLoadFailure(t, root, env, "requires go1.27")
			write("dep/dep.go", "//go:build go1.27\n\n"+dep)
			if errs := Check(t.Context(), root, env, "", []string{"."}); len(errs) != 0 {
				t.Fatalf("%s: valid release tag: %v", mode, errs)
			}
		}
	}
}

// TestInvalidGeneratedSource protects existing files when a custom header
// prevents the formatter from producing valid Go.
func TestInvalidGeneratedSource(t *testing.T) {
	root, write := declarationFixture(t)
	write("wire.go", `//go:build wireinject

package app
import "github.com/goforj/wire"
func Init() int { wire.Build(wire.Value(1)); return 0 }
`)
	const before = "//go:build !wireinject\n\npackage app\n"
	write("wire_gen.go", before)
	opts := &GenerateOptions{Header: []byte("package broken\n")}
	got, errs := Generate(t.Context(), root, declarationCacheEnv(t), []string{"."}, opts)
	if len(errs) != 0 || len(got) != 1 || len(got[0].Errs) == 0 || len(got[0].Content) != 0 {
		t.Fatalf("format failure must not produce writable content: %v, %+v", errs, got)
	}
	if wrote, err := got[0].CommitWithStatus(); wrote || err != nil {
		t.Fatalf("wrote=%v, err=%v", wrote, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "wire_gen.go")); err != nil || string(data) != before {
		t.Fatalf("overwrote existing injector: %v, %s", err, data)
	}
}

// TestEmptyWildcard distinguishes an empty match from a missing package.
// A project may have no injectors for the selected build tags.
func TestEmptyWildcard(t *testing.T) {
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	write("empty/inactive.go", "//go:build wire_disabled\n\npackage empty\n")
	for _, pattern := range []string{"./empty/...", "./absent/...", "./absent"} {
		wantError := pattern != "./empty/..."
		for range 2 {
			patterns := []string{pattern}
			got, errs := Generate(t.Context(), root, env, patterns, nil)
			if len(got) != 0 || (len(errs) > 0) != wantError {
				t.Fatalf("generate %s: %v, %v", pattern, got, errs)
			}
			if errs := Check(t.Context(), root, env, "", patterns); (len(errs) > 0) != wantError {
				t.Fatalf("check %s: %v", pattern, errs)
			}
			info, errs := Load(t.Context(), root, env, "", patterns)
			if (len(errs) > 0) != wantError || !wantError && (len(info.Injectors) != 0 || len(info.Sets) != 0) {
				t.Fatalf("show %s: %v, %v", pattern, info, errs)
			}
		}
	}
}

// TestGoUpgrade runs an older binary with a newer project toolchain in CI.
// Go 1.27 added a generic method to rand.Rand without changing rand.New.
func TestGoUpgrade(t *testing.T) {
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	patterns := []string{"."}
	goEnv := exec.CommandContext(t.Context(), "go", "env", "GOVERSION")
	goEnv.Dir, goEnv.Env = root, env
	out, err := goEnv.Output()
	if err != nil {
		t.Fatal(err)
	}
	active := strings.TrimSpace(string(out))
	write("wire.go", `//go:build wireinject

package app
import "github.com/goforj/wire"
func Init() int { wire.Build(wire.Value(42)); return 0 }
`)
	check := func(cache string, wantHit bool, want string) {
		t.Helper()
		hit := false
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			hit = hit || label == "generate.output_cache=hit"
		})
		got, errs := Generate(ctx, root, append(env, "WIRE_OUTPUT_CACHE="+cache), patterns, nil)
		if len(errs) != 0 || len(got) != 1 || len(got[0].Errs) != 0 || hit != wantHit ||
			!bytes.Contains(got[0].Content, []byte(want)) {
			t.Fatalf("cache=%s, hit=%t: %v, %+v", cache, hit, errs, got)
		}
	}
	write("release.go", "//go:build go1.27\n\npackage app\nconst Answer = 42\n")
	check("1", false, "func Init() int")
	check("1", true, "func Init() int")
	const src = `//go:build wireinject

package app

import (
	"math/rand/v2"

	"github.com/goforj/wire"
)

func Random(src rand.Source) *rand.Rand {
	wire.Build(rand.New)
	return nil
}
`
	write("wire.go", src)
	if version.Compare(active, "go1.27") >= 0 && version.Compare(runtime.Version(), "go1.27") < 0 {
		got, errs := Generate(t.Context(), root, env, patterns, nil)
		if len(got) != 0 || len(errs) != 1 {
			t.Fatalf("expected an error before generation: %+v, %v", got, errs)
		}
		for _, want := range []string{".go:", runtime.Version(), active, "rebuild Wire"} {
			if !strings.Contains(errs[0].Error(), want) {
				t.Errorf("missing %q in %v", want, errs)
			}
		}
		for _, name := range []string{"wire.go", "sub/local.go"} {
			write(name, "//go:build go1.27\n\npackage app\ntype Box struct{}\nfunc (Box) Map[T any](v T) T { return v }\n")
		}
		local := fmt.Sprint(Check(t.Context(), root, env, "", []string{"./..."}))
		if !strings.Contains(local, "wire.go:5:") || !strings.Contains(local, "local.go:5:") || strings.Count(local, "rebuild Wire") != 1 {
			t.Fatalf("expected both diagnostics and one rebuild hint: %s", local)
		}
		// A targeted command must reject partial types even when only the
		// imported package uses newer syntax and the injector itself parses.
		write("wire.go", `//go:build wireinject

package app
import (
	"example.com/di/sub"
	"github.com/goforj/wire"
)
func Init() int { wire.Build(sub.New); return 0 }
`)
		write("sub/local.go", `//go:build go1.27

package sub
type Box struct{}
func (Box) Map[T any](v T) T { return v }
func New() int { return Box{}.Map(42) }
`)
		got, errs = Generate(t.Context(), root, env, patterns, nil)
		if len(got) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), "local.go:5:") || !strings.Contains(errs[0].Error(), "rebuild Wire") {
			t.Fatalf("expected a rebuild hint for the imported package: %v, %v", got, errs)
		}
		return
	}
	check("0", false, "rand.New(src)")
	check("1", false, "rand.New(src)")
	check("1", true, "rand.New(src)")
	write("wire.go", src+"func Seed() uint64 { wire.Build(rand.Uint64); return 0 }\n")
	check("1", false, "rand.Uint64()")
	write("wire.go", src)
	check("1", false, "rand.New(src)")
	write("invalid.go", "package app\nvar _ int = false\n")
	if errs := Check(t.Context(), root, env, "", patterns); len(errs) != 1 || !strings.Contains(errs[0].Error(), "invalid.go:2:") {
		t.Fatalf("lost local type error: %v", errs)
	}
}

// TestRootsContainingOnlyTests preserves valid sibling injectors when a pattern also
// selects a package containing only internal or external tests.
func TestRootsContainingOnlyTests(t *testing.T) {
	for _, name := range []string{"integration", "integration_test"} {
		t.Run(name, func(t *testing.T) {
			root, write := declarationFixture(t)
			env := declarationCacheEnv(t)
			write("integration/service_test.go", "package "+name+"\n")
			write("service/wire.go", `//go:build wireinject

package service

import "github.com/goforj/wire"

func Init() int { wire.Build(wire.Value(42)); return 0 }
`)
			all := []string{"./..."}
			for range 2 {
				for _, patterns := range [][]string{all, {"./integration"}} {
					if errs := Check(t.Context(), root, env, "", patterns); len(errs) != 0 {
						t.Fatalf("check %v: %v", patterns, errs)
					}
				}
				info, errs := Load(t.Context(), root, env, "", all)
				if len(errs) != 0 || len(info.Injectors) != 1 {
					t.Fatalf("show: %v, %v", info, errs)
				}
				got, errs := Generate(t.Context(), root, env, all, nil)
				if len(errs) != 0 || len(got) != 2 {
					t.Fatalf("generate: %v, %v", got, errs)
				}
				if got[0].PkgPath != "example.com/di/integration" || len(got[0].Errs) != 0 || got[0].OutputPath != "" || len(got[0].Content) != 0 ||
					len(got[1].Errs) != 0 || !bytes.Contains(got[1].Content, []byte("func Init() int")) {
					t.Fatalf("expected an empty test-only result and a generated sibling, got %+v", got)
				}
			}
			for _, patterns := range [][]string{{"./integration"}, {"./...", "./integration"}} {
				got, errs := Generate(t.Context(), root, env, patterns, nil)
				if len(errs) != 0 || len(got) == 0 || len(got[0].Errs) != 1 || !strings.Contains(got[0].Errs[0].Error(), "no files to derive output directory") {
					t.Fatalf("explicit test-only target %v lost its diagnostic: %+v, %v", patterns, got, errs)
				}
			}
			write("integration/init.go", `//go:build wireinject

package integration

import "github.com/goforj/wire"

func New() int { wire.Build(wire.Value(3)); return 0 }
`)
			got, errs := Generate(t.Context(), root, env, all, nil)
			if len(errs) != 0 || len(got) != 2 || !bytes.Contains(got[0].Content, []byte("func New() int")) {
				t.Fatalf("new injector hidden by cached test-only result: %+v, %v", got, errs)
			}
			if err := os.Remove(filepath.Join(root, "integration/init.go")); err != nil {
				t.Fatal(err)
			}
			write("service/bad.go", "package service\nimport _ \"example.com/di/integration\"\n")
			if errs := Check(t.Context(), root, env, "", all); len(errs) == 0 {
				t.Fatal("test-only package accepted as an import")
			}
		})
	}
}

// TestPackageSelectionAfterTestEdits keeps explicit roots in sync with the
// tests that give an otherwise empty directory its package name.
func TestPackageSelectionAfterTestEdits(t *testing.T) {
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	write("service/service.go", "package service\n")
	write("integration/x_test.go", "package integration\n")
	patterns := []string{"./service", "./integration"}
	check := func(wantError bool) {
		t.Helper()
		errs := Check(t.Context(), root, env, "", patterns)
		if (len(errs) != 0) != wantError {
			t.Fatalf("want error=%t, got %v", wantError, errs)
		}
	}
	check(false)
	write("integration/y_test.go", "package unrelated\n")
	check(true)
	write("integration/y_test.go", "package integration_test\n")
	check(false)
	write("integration/y_test.go", "package unrelated\n")
	check(true)
	write("integration/y_test.go", "package integration\n")
	check(false)
	for _, name := range []string{"x_test.go", "y_test.go"} {
		if err := os.Remove(filepath.Join(root, "integration", name)); err != nil {
			t.Fatal(err)
		}
	}
	check(true)
}

// TestMixedWildcardRoots checks each requested directory independently. An
// earlier match must not mask a selection error or a symlinked injector.
func TestMixedWildcardRoots(t *testing.T) {
	root, write := declarationFixture(t)
	const injector = "//go:build wireinject\n\npackage app\nimport \"github.com/goforj/wire\"\nfunc New() int {return 1}\nfunc Init() int {wire.Build(New);return 0}\n"
	write("wire.go", injector)
	write("nested/wire.go", injector)
	write("nested/empty/_ignored.go", "package empty\n")
	env := declarationCacheEnv(t)
	for _, pattern := range []string{"./nested/...", "./nested/empty/..."} {
		patterns := []string{".", pattern}
		for range 2 {
			gens, errs := Generate(t.Context(), root, env, patterns, nil)
			if len(errs) != 0 || len(gens) == 0 {
				t.Fatalf("valid %s: %v, %+v", pattern, errs, gens)
			}
		}
		write("nested/go.mod", "module example.com/other\n\ngo 1.25.0\n")
		for range 2 {
			gens, errs := Generate(t.Context(), root, env, patterns, nil)
			if len(gens) != 0 || len(errs) != 1 || !strings.Contains(errs[0].Error(), "does not contain main module") {
				t.Fatalf("nested %s: %v, %+v", pattern, errs, gens)
			}
		}
		if err := os.Remove(filepath.Join(root, "nested/go.mod")); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("symlink", func(t *testing.T) {
		if err := os.Symlink("nested", filepath.Join(root, "link")); err != nil {
			t.Skip(err)
		}
		for range 2 {
			gens, errs := Generate(t.Context(), root, env, []string{".", "./link/..."}, nil)
			if len(errs) != 0 || len(gens) != 2 || len(gens[0].Content) == 0 || len(gens[1].Content) == 0 {
				t.Fatalf("symlink: %v, %+v", errs, gens)
			}
		}
	})
}

// TestDeclarationSourceErrors preserves the Go file, line and column when
// package discovery and the parser both diagnose the same source file.
func TestDeclarationSourceErrors(t *testing.T) {
	for _, tc := range []struct{ name, src, want string }{
		{"missing clause", "// file\n", "wire.go:1:9: expected 'package'"},
		{"mixed packages", "package other\n", "wire.go:1:1: package other; expected package app"},
		{"invalid import", "package app\nimport \"invalid path\"\n", "wire.go:2:8: invalid import path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, write := declarationFixture(t)
			write("app.go", "package app\n")
			write("wire.go", tc.src)
			env := declarationCacheEnv(t)
			for range 2 {
				_, errs := Generate(t.Context(), root, env, []string{"."}, nil)
				if len(errs) == 0 || !strings.Contains(errs[0].Error(), tc.want) {
					t.Fatalf("generation errors: %v, want %q", errs, tc.want)
				}
			}
		})
	}
}

// TestSourceImportCycle reports the chain from the selected root, independent
// of the order in which the loader discovers packages.
func TestSourceImportCycle(t *testing.T) {
	root, write := declarationFixture(t)
	write("app.go", "package app\nimport _ \"example.com/di/dep\"\n")
	write("dep/dep.go", "package dep\nimport _ \"example.com/di/other\"\n")
	write("other/other.go", "package other\nimport _ \"example.com/di/dep\"\n")
	env := declarationCacheEnv(t)
	const want = "import cycle not allowed: import stack: [example.com/di example.com/di/dep example.com/di/other example.com/di/dep]"
	for range 3 {
		if errs := Check(t.Context(), root, env, "", []string{"."}); len(errs) != 1 || !strings.Contains(errs[0].Error(), want) {
			t.Fatalf("import cycle: %v", errs)
		}
	}
}

// TestTaggedProviderSelection checks that adding wireinject preserves Go's
// two ways of interpreting the -tags argument.
func TestTaggedProviderSelection(t *testing.T) {
	root, write := declarationFixture(t)
	write("wire.go", "//go:build wireinject\n\npackage app\nimport \"github.com/goforj/wire\"\nfunc Init() int {wire.Build(Set); return 0}\n")
	write("default.go", "//go:build !extra || !more\n\npackage app\nimport \"github.com/goforj/wire\"\nfunc Normal() int { return 1 }\nvar Set = wire.NewSet(Normal)\n")
	write("extra.go", "//go:build extra && more\n\npackage app\nimport \"github.com/goforj/wire\"\nfunc Extra() int { return 2 }\nvar Set = wire.NewSet(Extra)\n")
	env := declarationCacheEnv(t)
	for _, mode := range []string{"auto", "custom", "fallback"} {
		for _, tc := range []struct{ tags, want string }{
			{"extra,more", "Extra()"},
			{"extra more", "Extra()"},
			{"'extra' more", "Extra()"},
			{`"extra" more`, "Extra()"},
			{"'extra more'", "Normal()"},
			{`extra,"more"`, "Normal()"},
		} {
			tags := tc.tags
			opts := &GenerateOptions{Tags: tags}
			gens, errs := Generate(t.Context(), root, append(env, "WIRE_LOADER_MODE="+mode), []string{"."}, opts)
			if len(errs) != 0 || len(gens) != 1 || len(gens[0].Errs) != 0 || !bytes.Contains(gens[0].Content, []byte(tc.want)) {
				t.Fatalf("mode=%s tags=%q: want %s, got %v and %d results", mode, tags, tc.want, errs, len(gens))
			}
			if mode == "auto" {
				write("wire_gen.go", string(gens[0].Content))
				generate := exec.CommandContext(t.Context(), "go", "generate", "-n", ".")
				generate.Dir, generate.Env = root, env
				if out, err := generate.CombinedOutput(); err != nil || !strings.Contains(string(out), "gen -tags "+tags) {
					t.Fatalf("go generate lost tags %q: %v\n%s", tags, err, out)
				}
				cmd := exec.CommandContext(t.Context(), "go", "test", "-tags="+tags, ".")
				cmd.Dir, cmd.Env = root, env
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("tagged build: %v\n%s", err, out)
				}
			}
		}
		for _, tags := range []string{"extra, more", "'extra"} {
			gens, errs := Generate(t.Context(), root, append(env, "WIRE_LOADER_MODE="+mode), []string{"."}, &GenerateOptions{Tags: tags})
			if len(gens) != 0 || !strings.Contains(fmt.Sprint(errs), "tags") {
				t.Fatalf("mode=%s tags=%q: expected Go's tag diagnostic, got %v", mode, tags, errs)
			}
		}
	}
}

// TestProviderVariable follows constructor aliases through packages that
// have no direct dependency on Wire. Only the initializer identifies the call.
func TestProviderVariable(t *testing.T) {
	root, write := declarationFixture(t)
	write("impl/impl.go", "package impl\nfunc New() int { return 42 }\nfunc Other() int { return 7 }\n")
	write("facade/new.go", "package facade\nimport \"example.com/di/impl\"\nvar New = impl.New\n")
	write("api/api.go", "package api\nimport \"example.com/di/facade\"\nvar Constructor = facade.New\n")
	write("wire.go", "//go:build wireinject\n\npackage app\nimport (\"github.com/goforj/wire\"; \"example.com/di/api\")\nfunc Init() int {wire.Build(api.Constructor); return 0}\n")
	env := declarationCacheEnv(t)
	for _, name := range []string{"New", "Other", "New"} {
		write("facade/new.go", "package facade\nimport \"example.com/di/impl\"\nvar New = impl."+name+"\n")
		for _, cache := range []string{"0", "1", "1"} {
			gens, errs := Generate(t.Context(), root, append(env, "WIRE_OUTPUT_CACHE="+cache), []string{"."}, nil)
			if len(errs) > 0 || len(gens) != 1 || len(gens[0].Errs) != 0 || !bytes.Contains(gens[0].Content, []byte("impl."+name+"()")) {
				t.Fatalf("%s cache=%s: %v, %+v", name, cache, errs, gens)
			}
			if errs := Check(t.Context(), root, env, "", []string{"."}); len(errs) > 0 {
				t.Fatalf("check %s: %v", name, errs)
			}
		}
	}
}

// TestProviderSetVariable checks a re-export whose static type gives no
// indication that Wire needs its initializer.
func TestProviderSetVariable(t *testing.T) {
	root, write := declarationFixture(t)
	write("service/set.go", "package service\nimport \"github.com/goforj/wire\"\nfunc New() int {return 42}\nvar Set = wire.NewSet(New)\n")
	write("api/api.go", "package api\nimport \"example.com/di/service\"\nvar Set any = service.Set\n")
	write("wire.go", "//go:build wireinject\n\npackage app\nimport (\"github.com/goforj/wire\"; \"example.com/di/api\")\nfunc Init() int {wire.Build(api.Set); return 0}\n")
	env := declarationCacheEnv(t)
	for range 2 {
		gens, errs := Generate(t.Context(), root, env, []string{"."}, nil)
		if len(errs) != 0 || len(gens) != 1 || len(gens[0].Errs) != 0 || !bytes.Contains(gens[0].Content, []byte("service.New()")) {
			t.Fatalf("provider set: %v, %+v", errs, gens)
		}
	}
	write("api/api.go", "package api\nfunc pair() (int, int) {return 1, 2}\nvar _, Set = pair()\n")
	errs := Check(t.Context(), root, env, "", []string{"."})
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "is not a provider") {
		t.Fatalf("unsupported multi-valued initializer: %v", errs)
	}
}

// TestPredeclaredProvider requires an ordinary diagnostic when the argument
// has no declaring package. Failed edits must preserve the previous injector.
func TestPredeclaredProvider(t *testing.T) {
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	const src = "//go:build wireinject\n\npackage app\nimport \"github.com/goforj/wire\"\nfunc New() int {return 42}\nfunc Init() int {wire.Build(%s);return 0}\n"
	write("wire.go", fmt.Sprintf(src, "New"))
	good, errs := Generate(t.Context(), root, env, []string{"."}, nil)
	if len(errs) != 0 || len(good) != 1 || len(good[0].Content) == 0 {
		t.Fatalf("initial generation: %v, %+v", errs, good)
	}
	if err := good[0].Commit(); err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"nil", "true", "false"} {
		write("wire.go", fmt.Sprintf(src, arg))
		gens, errs := Generate(t.Context(), root, env, []string{"."}, nil)
		if len(errs) != 0 || len(gens) != 1 || len(gens[0].Content) != 0 {
			t.Fatalf("%s: %v, %+v", arg, errs, gens)
		}
		for _, failures := range [][]error{gens[0].Errs, Check(t.Context(), root, env, "", []string{"."})} {
			if len(failures) != 1 || !strings.Contains(failures[0].Error(), "wire.go:6:29: "+arg+" is not a provider") {
				t.Fatalf("%s: %v", arg, failures)
			}
		}
		if err := gens[0].Commit(); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(good[0].OutputPath); err != nil || !bytes.Equal(got, good[0].Content) {
			t.Fatalf("%s changed the previous injector: %v", arg, err)
		}
	}
}

// TestInaccessibleProvider checks the actual call that Wire will emit. An
// exported variable can point at a name private to the provider package.
func TestInaccessibleProvider(t *testing.T) {
	root, write := declarationFixture(t)
	write("service/set.go", `package service
import "github.com/goforj/wire"
func makeValue() int {return 42}
var New = makeValue
var Set = wire.NewSet(makeValue)
type builder struct{}
func (builder) Make() int {return 7}
func (builder) hidden() int {return 4}
func Create() builder {return builder{}}
var instance builder
var Instance builder
var Bound = instance.Make
var Hidden = Instance.hidden
var Method = builder.Make
var Public = Instance.Make
type Box[T any] struct{}
func (Box[T]) Make() int {return 8}
func CreateBox() Box[builder] {return Box[builder]{}}
var Generic = Box[builder].Make
`)
	const injector = `//go:build wireinject

package app
import ("github.com/goforj/wire";"example.com/di/service")
func Init() int {wire.Build(%s);return 0}
`
	env := declarationCacheEnv(t)
	for _, tc := range []struct{ providers, private string }{
		{"service.New", "makeValue"},
		{"service.Set", "makeValue"},
		{"service.Bound", "instance"},
		{"service.Hidden", "hidden"},
		{"service.Method, service.Create", "builder"},
		{"service.Generic, service.CreateBox", "builder"},
	} {
		write("wire.go", fmt.Sprintf(injector, tc.providers))
		gens, errs := Generate(t.Context(), root, env, []string{"."}, nil)
		if len(errs) > 0 || len(gens) != 1 || len(gens[0].Content) > 0 {
			t.Fatalf("%s: %v, %+v", tc.providers, errs, gens)
		}
		_, show := Load(t.Context(), root, env, "", []string{"."})
		for _, failures := range [][]error{gens[0].Errs, Check(t.Context(), root, env, "", []string{"."}), show} {
			if len(failures) != 1 || !strings.Contains(failures[0].Error(), "unexported identifier "+tc.private) {
				t.Fatalf("%s: %v", tc.providers, failures)
			}
		}
	}
	// Calling an exported method on an exported variable does not need to
	// name its private type. Private functions also work in their own package.
	write("wire.go", fmt.Sprintf(injector, "service.Public"))
	write("service/wire.go", "//go:build wireinject\n\npackage service\nimport \"github.com/goforj/wire\"\nfunc Local() int {wire.Build(New);return 0}\n")
	gens, errs := Generate(t.Context(), root, env, []string{".", "./service"}, nil)
	if len(errs) > 0 || len(gens) != 2 {
		t.Fatalf("accessible providers: %v, %+v", errs, gens)
	}
	for _, g := range gens {
		if len(g.Errs) > 0 || len(g.Content) == 0 {
			t.Fatalf("%s: %v", g.PkgPath, g.Errs)
		}
		if err := g.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), "go", "test", "./...")
	cmd.Dir, cmd.Env = root, env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build accessible providers: %v\n%s", err, out)
	}
}

// TestDeclarationGeneration verifies the actual path taken as well as the generated bytes.
func TestDeclarationGeneration(t *testing.T) {
	root, write := declarationFixture(t)
	const service = `package service
type Server struct { Port int }
func NewServer() *Server {return &Server{Port:80}}
func (*Server) Serve() {}
`
	write("service/service.go", service)
	write("app/other.go", `package app
var server int
type Handler interface {Serve()}
`)
	write("app/unused.go", "//go:build disabled\n\npackage app\nfunc Broken(\n")
	write("nested/go.mod", "module example.com/nested\n")
	write("nested/invalid.go", "package invalid\nfunc Broken() { wire.Build(\n")
	const prefix = `//go:build wireinject

package app
import (
 di "github.com/goforj/wire"
 svc "example.com/di/service"
)
`
	const injector = `func Init() Handler {
 di.Build(svc.NewServer,di.Bind(new(Handler),new(*svc.Server)))
 return nil
}
`
	write("app/wire.go", prefix+injector)
	env := append(os.Environ(), "GOENV=off", "GOWORK=off", "GOFLAGS=", "WIRE_OUTPUT_CACHE=0", "WIRE_LOADER_MODE=auto", "WIRE_CACHE_DIR="+filepath.Join(root, "cache"))
	generate := func(pattern, mode string, fast bool) []byte {
		t.Helper()
		used := false
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			if label == "generate.loader=declarations" {
				used = true
			}
		})
		gens, errs := Generate(ctx, root, append(env, "WIRE_LOADER_MODE="+mode), []string{pattern}, nil)
		if len(errs) != 0 || len(gens) != 1 || len(gens[0].Errs) > 0 || len(gens[0].Content) == 0 {
			t.Fatalf("generation failed for %s (%s): %v %+v", pattern, mode, errs, gens)
		}
		if used != fast {
			t.Fatalf("declaration loader for %s (%s) = %v, want %v", pattern, mode, used, fast)
		}
		return gens[0].Content
	}
	got := generate("./app", "auto", true)
	if _, err := os.Stat(filepath.Join(root, "cache")); !os.IsNotExist(err) {
		t.Fatalf("unexpected cache access: %v", err)
	}
	for _, other := range [][]byte{generate("example.com/di/app", "auto", true), generate("./app", "fallback", false)} {
		if !bytes.Equal(got, other) {
			t.Fatalf("output mismatch:\n%s\n%s", got, other)
		}
	}
	// Warm output and discovery separately before changing only a function body.
	warm := append(env, "WIRE_OUTPUT_CACHE=1", "WIRE_LOADER_ARTIFACTS=1")
	for range 2 {
		results, errs := Generate(t.Context(), root, warm, []string{"./app"}, nil)
		if len(errs) != 0 || len(results) != 1 || !bytes.Equal(results[0].Content, got) {
			t.Fatalf("warm generation failed: %v", errs)
		}
	}
	write("app/other.go", `package app
var server int
type Handler interface {Serve()}
func broken() int {return "wrong"}
`)
	if _, errs := Generate(t.Context(), root, warm, []string{"./app"}, nil); len(errs) == 0 || !strings.Contains(fmt.Sprint(errs), "wrong") {
		t.Fatalf("cached discovery missed invalid body: %v", errs)
	}
	write("app/other.go", `package app
var server int
type Handler interface {Serve()}
`)
	// An unexported slice changes comparability even when Wire never reads it.
	write("service/service.go", strings.Replace(service, "Port int", "Port int; hidden []byte", 1))
	write("app/wire.go", prefix+injector+"\nvar invalid map[svc.Server]int\n")
	if _, errs := Generate(t.Context(), root, env, []string{"./app"}, nil); !strings.Contains(fmt.Sprint(errs), "invalid map key") {
		t.Fatalf("missing map key diagnostic: %v", errs)
	}
	write("service/service.go", service)
	write("app/wire.go", prefix+injector)
	write("bad/bad.go", "package bad\nvar Bad = missing\n")
	if _, errs := Generate(t.Context(), root, env, []string{"./..."}, nil); len(errs) == 0 || !strings.Contains(fmt.Sprint(errs), "missing") {
		t.Fatalf("wildcard missed invalid sibling: %v", errs)
	}
	for _, name := range []string{"NewServer", "ProvideServer"} {
		write("service/service.go", strings.ReplaceAll(service, "NewServer", name))
		write("app/wire.go", prefix+strings.ReplaceAll(injector, "NewServer", name))
		src := generate("./app", "auto", true)
		if !bytes.Equal(src, generate("./app", "fallback", false)) || !bytes.Contains(src, []byte(name+"(")) {
			t.Fatalf("stale provider %s:\n%s", name, src)
		}
		write("app/wire_gen.go", string(src))
		cmd := exec.CommandContext(t.Context(), "go", "build", "./app")
		cmd.Dir = root
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build: %v\n%s", err, out)
		}
	}
	write("app/wire.go", prefix+injector)
	for _, edit := range []struct{ before, after, want string }{
		{"NewServer()", "NewServer(port int)", "no provider found for int"},
		{"Serve()", "Changed()", "does not implement"},
		{"NewServer()", "NewServer(self *Server)", "cycle"},
	} {
		write("service/service.go", strings.ReplaceAll(service, edit.before, edit.after))
		diagnostic := func(mode string) string {
			t.Helper()
			var fresh, repeated bool
			ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
				switch label {
				case "loader.declarations.golist.wall":
					fresh = true
				case "loader.discovery.golist.wall":
					repeated = true
				}
			})
			results, errs := Generate(ctx, root, append(env, "WIRE_LOADER_MODE="+mode, "WIRE_OUTPUT_CACHE=0"), []string{"./app"}, nil)
			if mode == "auto" && (!fresh || repeated) {
				t.Fatalf("provider error should reuse discovery: fresh=%v repeated=%v", fresh, repeated)
			}
			for _, r := range results {
				errs = append(errs, r.Errs...)
			}
			return fmt.Sprint(errs)
		}
		a, b := diagnostic("auto"), diagnostic("fallback")
		if a != b || !strings.Contains(a, edit.want) {
			t.Fatalf("after %q: auto %s, fallback %s", edit.after, a, b)
		}
	}
	write("service/service.go", service)
	write("app/wire.go", prefix+`func Init() *svc.Server {di.Build(di.Struct(new(svc.Server),"*"),di.Value(42));return nil}
`)
	if !bytes.Equal(generate("./app", "auto", true), generate("./app", "fallback", false)) {
		t.Fatal("field-based generation mismatch")
	}
	write("app/wire.go", `//go:build wireinject

package app
import "github.com/goforj/wire"
func Init() [Size]byte { wire.Build(Bytes); return [Size]byte{} }
`)
	write("app/layout.go", `package app
import layout "unsafe"
type Data struct { X int64 }
const Size = layout.Sizeof(*new(Data))
func Bytes() [Size]byte { return [Size]byte{} }
`)
	src := generate("./app", "auto", true)
	if !bytes.Equal(src, generate("./app", "fallback", false)) || !bytes.Contains(src, []byte("[8]byte")) {
		t.Fatalf("incorrect layout:\n%s", src)
	}
	write("app/wire_gen.go", string(src))
	cmd := exec.CommandContext(t.Context(), "go", "build", "./app")
	cmd.Dir = root
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("layout build: %v\n%s", err, out)
	}
	write("app/wire.go", prefix+injector)
	write("app/layout.go", "package app\n")
	write("app/other.go", `package app
var server int
type Handler interface {Serve()}
func broken() int {return "wrong"}
`)
	if _, errs := Generate(t.Context(), root, env, []string{"./app"}, nil); len(errs) == 0 || !strings.Contains(fmt.Sprint(errs), "wrong") {
		t.Fatalf("invalid function body passed generation: %v", errs)
	}
	if _, errs := Load(t.Context(), root, env, "", []string{"./app"}); len(errs) == 0 || !strings.Contains(fmt.Sprint(errs), "wrong") {
		t.Fatalf("strict check missed invalid return: %v", errs)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, errs := Generate(ctx, root, env, []string{"./app"}, nil); len(errs) != 1 || errs[0] != context.Canceled {
		t.Fatalf("cancellation: %v", errs)
	}
}

// TestCheckAndShowPositions requires exact source locations when showing
// named sets. A successful check can use saved declarations for the same input.
func TestCheckAndShowPositions(t *testing.T) {
	repo, err := importBenchRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	wd, err := filepath.EvalSymlinks(createImportBenchFixture(t, 1, "github.com/goforj/wire", repo))
	if err != nil {
		t.Fatal(err)
	}
	writeAppShapeFile(t, filepath.Join(wd, "set.go"), `package app
import (
	"time"
	"github.com/goforj/wire"
	"example.com/importbench/dep0000"
)
var Set = wire.NewSet(dep0000.Provide, time.Now)
`)
	env := append(os.Environ(), "GOFLAGS=-mod=mod", "GOENV=off", "GOWORK=off", "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_LOADER_MODE=auto")
	patterns := []string{"."}
	for range 2 {
		used := false
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			used = used || label == "load.packages.backend=declarations"
		})
		if errs := Check(ctx, wd, env, "", patterns); len(errs) > 0 || !used {
			t.Fatalf("check declarations=%t, errors=%v", used, errs)
		}
		loads := 0
		ctx = WithTiming(t.Context(), func(label string, _ time.Duration) {
			if label == "load.packages.backend=declarations" {
				loads++
			}
		})
		info, errs := Load(ctx, wd, env, "", patterns)
		if len(errs) > 0 || len(info.Injectors) != 1 {
			t.Fatalf("show: %v, %v", info, errs)
		}
		if loads != 1 {
			t.Fatalf("show loaded the package graph %d times to display two providers", loads)
		}
		set := info.Sets[ProviderSetID{ImportPath: "example.com/importbench/app", VarName: "Set"}]
		if set == nil || len(set.Providers) != 2 {
			t.Fatalf("missing provider: %v", set)
		}
		pos := info.Fset.Position(set.Providers[0].Pos)
		if filepath.Base(pos.Filename) != "dep.go" || pos.Line != 5 || pos.Column != 6 {
			t.Fatalf("show position = %s, want dep.go:5:6", pos)
		}
		if pos := info.Fset.Position(set.Providers[1].Pos); pos.Column != 6 {
			t.Fatalf("missing column for time.Now: %s", pos)
		}
	}
	writeAppShapeFile(t, filepath.Join(filepath.Dir(wd), "dep0000/dep.go"), strings.Replace(importBenchDepFile(0, "base"), "Provide()", "Provide(string)", 1))
	got := fmt.Sprint(Check(t.Context(), wd, env, "", patterns))
	want := fmt.Sprint(Check(t.Context(), wd, append(env, "WIRE_LOADER_MODE=fallback"), "", patterns))
	if got != want || !strings.Contains(got, "no provider found for string") {
		t.Fatalf("check lost diagnostic details:\n%s\nwant:\n%s", got, want)
	}
}

// TestShowSetWithInvalidInjector keeps the provider name's source column
// when show prints a usable set alongside a failing injector.
func TestShowSetWithInvalidInjector(t *testing.T) {
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	write("dep/dep.go", "package dep\nfunc New() int { return 42 }\n")
	write("wire.go", `//go:build wireinject

package app

import ("example.com/di/dep"; "github.com/goforj/wire")

var Set = wire.NewSet(dep.New)
func Init() string { wire.Build(Set); return "" }
`)
	for range 2 {
		info, errs := Load(t.Context(), root, env, "", []string{"."})
		if info == nil || len(errs) != 1 || !strings.Contains(errs[0].Error(), "no provider found for string") {
			t.Fatalf("missing injector error: %v", errs)
		}
		set := info.Sets[ProviderSetID{ImportPath: "example.com/di", VarName: "Set"}]
		if set == nil || len(set.Providers) != 1 {
			t.Fatalf("missing named set: %v", set)
		}
		pos := info.Fset.Position(set.Providers[0].Pos)
		if filepath.Base(pos.Filename) != "dep.go" || pos.Line != 2 || pos.Column != 6 {
			t.Fatalf("provider position = %s, want dep.go:2:6", pos)
		}
	}
}

// declarationCacheEnv isolates the request cache and enables the default loader.
func declarationCacheEnv(t *testing.T) []string {
	t.Helper()
	return append(os.Environ(), "GOWORK=off", "GOENV=off", "GOFLAGS=", "WIRE_LOADER_MODE=auto",
		"WIRE_CACHE_DIR="+t.TempDir(), "WIRE_LOADER_ARTIFACTS=1", "WIRE_OUTPUT_CACHE=1")
}

// TestGenerateTargetSnapshot changes GOENV after discovery and restores it
// before publication. A second read could cache 32-bit output for a 64-bit target.
func TestGenerateTargetSnapshot(t *testing.T) {
	root, write := declarationFixture(t)
	env := append(declarationCacheEnv(t), "GOOS=linux", "GOARCH=", "CGO_ENABLED=0", "GOENV="+filepath.Join(root, "goenv"))
	const injector = `//go:build wireinject

package app
import (
	"unsafe"
	"github.com/goforj/wire"
)
func Init() [unsafe.Sizeof(uintptr(0))]byte {
	wire.Build(wire.Value([unsafe.Sizeof(uintptr(0))]byte{}))
	return [unsafe.Sizeof(uintptr(0))]byte{}
}
`
	write("wire.go", injector)
	write("goenv", "GOARCH=amd64\n")
	for _, step := range []string{"fresh", "edit", "repeat"} {
		if step == "edit" {
			write("wire.go", injector+"\n")
		}
		var changed, restored, hit bool
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			switch label {
			case "generate.output_cache=miss":
				write("goenv", "GOARCH=386\n")
				changed = true
			case "generate.loader=declarations":
				write("goenv", "GOARCH=amd64\n")
				restored = true
			case "generate.output_cache=hit":
				hit = true
			}
		})
		got, errs := Generate(ctx, root, env, []string{"."}, nil)
		if len(errs) != 0 || len(got) != 1 || len(got[0].Errs) != 0 {
			t.Fatalf("%s: generation failed: %v, %+v", step, errs, got)
		}
		if !bytes.Contains(got[0].Content, []byte("func Init() [8]byte")) {
			t.Fatalf("%s: expected 64-bit output, got\n%s", step, got[0].Content)
		}
		wantHit := step == "repeat"
		if hit != wantHit || !wantHit && !(changed && restored) {
			t.Fatalf("%s: changed=%t restored=%t hit=%t", step, changed, restored, hit)
		}
	}
}

// TestCheckAfterProviderEdit verifies that one edit does not permanently
// switch subsequent checks back to parsing the dependency.
func TestCheckAfterProviderEdit(t *testing.T) {
	root, write := declarationFixture(t)
	write("wire.go", "//go:build wireinject\n\npackage app\nimport (\"example.com/di/dep\"; \"github.com/goforj/wire\")\nfunc Init() dep.T {wire.Build(dep.New); return dep.T{}}\n")
	env := declarationCacheEnv(t)
	for _, field := range []string{"", "N int", ""} {
		write("dep/dep.go", "package dep\ntype T struct{"+field+"}\nfunc New() T {return T{}}\n")
		for i := range 2 {
			reused := false
			ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
				reused = reused || label == "loader.declarations.reused=1"
			})
			if errs := Check(ctx, root, env, "", []string{"."}); len(errs) != 0 || reused != (i == 1) {
				t.Fatalf("field %q, check %d: reused=%v, errors=%v", field, i, reused, errs)
			}
		}
	}
}

// TestCheckDuringProviderEdit catches a compiler export that predates the
// source Wire fingerprints, even when the editor preserves the timestamp.
func TestCheckDuringProviderEdit(t *testing.T) {
	root, write := declarationFixture(t)
	write("wire.go", `//go:build wireinject

package app
import ("example.com/di/dep"; "github.com/goforj/wire")
func Init() int { wire.Build(dep.New); return 0 }
`)
	const file = "dep/dep.go"
	write(file, "package dep\nfunc New() int     { return 1 }\n")
	path := filepath.Join(root, file)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	env := append(declarationCacheEnv(t), "GOFLAGS=-trimpath")
	edited := false
	ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
		if edited || label != "loader.discovery.golist.wall" || elapsed == 0 {
			return
		}
		edited = true
		write(file, "package dep\nfunc New() string { return \"\" }\n")
		if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	})
	for i := range 3 {
		errs := Check(ctx, root, env, "", []string{"."})
		if !edited || !strings.Contains(fmt.Sprint(errs), "no provider found for int") {
			t.Errorf("check %d after edit=%t returned %v", i+1, edited, errs)
		}
	}
}

// checkDeclarationEdit compares cached bytes and diagnostics to a fresh run.
// Counting restored packages rules out a passing test that always takes the slow path.
func checkDeclarationEdit(t *testing.T, root string, env []string, pattern, name, reuse, want string) {
	t.Helper()
	var used string
	var declarations bool
	ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
		if value, ok := strings.CutPrefix(label, "loader.declarations.reused="); ok {
			used = value
		}
		declarations = declarations || label == "generate.loader=declarations"
	})
	generate := func(ctx context.Context, env []string) ([]byte, string) {
		gens, errs := Generate(ctx, root, env, []string{pattern}, nil)
		var output []byte
		for _, g := range gens {
			output = append(output, g.Content...)
			errs = append(errs, g.Errs...)
		}
		return output, fmt.Sprint(errs)
	}
	got, errs := generate(ctx, env)
	fresh, freshErrs := generate(t.Context(), append(env, "WIRE_OUTPUT_CACHE=0"))
	if !bytes.Equal(got, fresh) || errs != freshErrs || used != reuse {
		t.Fatalf("%s: reused %q, want %q, errors %s vs %s, equal output %t", name, used, reuse, errs, freshErrs, bytes.Equal(got, fresh))
	}
	if want != "" {
		if !strings.Contains(errs, want) {
			t.Fatalf("missing diagnostic %q in %s", want, errs)
		}
		return
	}
	if errs != "[]" || !declarations || !bytes.Contains(got, []byte(name+"(")) {
		t.Fatalf("%s: declarations=%t, errors=%s, output=%s", name, declarations, errs, got)
	}
}

// TestDeclarationDependencyEdits compares every cached result with fresh
// generation. The same named type arrives from cached declarations and through a
// local generic alias. Re-exported provider sets still need their expressions.
func TestDeclarationDependencyEdits(t *testing.T) {
	root, write := declarationFixture(t)
	const lib = `package lib
import "time"
type Stamp = time.Time
type Box[T any] struct{ Value T }
func New(t Stamp) Box[Stamp] { return Box[Stamp]{Value:t} }
`
	const set = `package providers
import ("github.com/goforj/wire";"example.com/di/lib")
var Set = wire.NewSet(lib.New)
`
	const injector = `//go:build wireinject

package app
import ("github.com/goforj/wire";"example.com/di/relay";"example.com/di/lib";"time"; _ "example.com/di/side")
func Now() time.Time { return time.Time{} }
func Init() lib.Box[time.Time] { wire.Build(relay.Set, Now); return lib.Box[time.Time]{} }
`
	write("lib/lib.go", lib)
	write("providers/set.go", set)
	write("side/side.go", "package side\nimport _ \"example.com/di/providers\"\n")
	write("relay/set.go", "package relay\nimport \"example.com/di/providers\"\nvar Set = providers.Set\n")
	env := declarationCacheEnv(t)
	check := func(name, reuse, want string) {
		t.Helper()
		write("app/wire.go", strings.ReplaceAll(injector, "Now", name))
		checkDeclarationEdit(t, root, env, "./app", name, reuse, want)
	}
	check("Now", "", "")
	check("Today", "1", "")
	check("Tomorrow", "1", "")
	// Reusing output after a body edit must not revive the old declarations.
	// The first actual check replaces them for the next edit.
	write("lib/lib.go", strings.Replace(lib, "Value:t", "Value:t.UTC()", 1))
	if gens, errs := Generate(t.Context(), root, env, []string{"./app"}, nil); len(errs) > 0 || len(gens) != 1 || len(gens[0].Errs) > 0 {
		t.Fatalf("body edit: %v %+v", errs, gens)
	}
	check("Later", "", "")
	check("Soon", "1", "")
	write("lib/lib.go", strings.Replace(lib, "t Stamp", "n int, t Stamp", 1))
	check("Future", "", "no provider found for int")
	write("lib/lib.go", strings.Replace(lib, "New(", "Next(", 1))
	write("providers/set.go", strings.Replace(set, "lib.New", "lib.Next", 1))
	check("Start", "", "")
	check("End", "1", "")
	write("lib/lib.go", strings.ReplaceAll(lib, "New(", "Other("))
	check("Missing", "", "set.go:3:27: undefined: lib.Next")
	write("lib/lib.go", lib)
	write("providers/set.go", set)
	check("Fixed", "", "")
	check("Again", "1", "")
	write("lib/extra.go", "package lib\n")
	check("Rediscover", "", "")
	check("Reused", "1", "")
	// The compiler can also supply time.Time indirectly through context.
	// The injector must agree with lib.Stamp even without importing time.
	const deadline = `//go:build wireinject

package app
import ("github.com/goforj/wire"; "example.com/di/relay"; "example.com/di/lib"; "context")
func Now(ctx context.Context) lib.Stamp { t, _ := ctx.Deadline(); return t }
func Init(ctx context.Context) lib.Box[lib.Stamp] { wire.Build(relay.Set, Now); return lib.Box[lib.Stamp]{} }
`
	write("app/wire.go", deadline)
	checkDeclarationEdit(t, root, env, "./app", "Now", "", "")
	write("app/wire.go", strings.ReplaceAll(deadline, "Now", "Deadline"))
	checkDeclarationEdit(t, root, env, "./app", "Deadline", "1", "")
}

// TestBodyEditBeforeInjectorEdit keeps one identity for a named type shared
// by the edited package, its cached importer and the injector.
func TestBodyEditBeforeInjectorEdit(t *testing.T) {
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	const model = `package model
import "time"
type Key int
func New() Key { return Key(time.Now().Unix()) }
`
	const injector = `//go:build wireinject

package app
import ("example.com/di/model"; "example.com/di/view"; "github.com/goforj/wire")
func Init() string { wire.Build(model.New, view.Render); return "" }
`
	write("model/model.go", model)
	write("view/view.go", "package view\nimport \"example.com/di/model\"\nfunc Render(k model.Key) string { return \"\" }\n")
	check := func(name, reused, want string) {
		t.Helper()
		write("app/wire.go", strings.Replace(injector, "Init", name, 1))
		checkDeclarationEdit(t, root, env, "./app", name, reused, want)
	}
	check("Init", "", "")
	check("Before", "2", "")
	for _, edit := range []string{"UnixMilli", "UnixNano"} {
		write("model/model.go", strings.Replace(model, "Unix", edit, 1))
		var hit bool
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			hit = hit || label == "generate.output_cache=hit"
		})
		if _, errs := Generate(ctx, root, env, []string{"./app"}, nil); !hit || len(errs) != 0 {
			t.Fatalf("body edit %s: hit=%t errors=%v", edit, hit, errs)
		}
	}
	check("After", "1", "")
	check("Next", "2", "")
	// Removing the only use of time puts a diagnostic on the import,
	// outside the edited function. A saved signature cannot detect it.
	write("model/model.go", strings.Replace(model, "Key(time.Now().Unix())", "1", 1))
	check("Unused", "", "imported and not used")
	write("model/model.go", model)
	check("Fixed", "1", "")
	write("model/model.go", strings.Replace(model, "New()", "New(enabled bool)", 1))
	check("Changed", "", "no provider found for bool")
}

// TestBodyEditDuringSave changes a pending body into a new signature after
// cache validation. The checker must not pair it with the old importers.
func TestBodyEditDuringSave(t *testing.T) {
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	const injector = `//go:build wireinject

package app
import ("example.com/di/model"; "github.com/goforj/wire")
func Init() int { wire.Build(model.New); return 0 }
`
	write("wire.go", injector)
	patterns := []string{"."}
	for _, body := range []string{"1", "2"} {
		write("model/model.go", "package model\nfunc New() int { return "+body+" }\n")
		if gens, errs := Generate(t.Context(), root, env, patterns, nil); len(errs) != 0 || len(gens) != 1 || len(gens[0].Errs) != 0 {
			t.Fatalf("seed: %v, %+v", errs, gens)
		}
	}
	write("wire.go", strings.Replace(injector, "Init", "Next", 1))
	saved := false
	ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
		if !saved && label == "loader.discovery.cache_read.wall" {
			saved = true
			write("model/model.go", "package model\nfunc New() string { return \"\" }\n")
		}
	})
	gens, errs := Generate(ctx, root, env, patterns, nil)
	for _, gen := range gens {
		errs = append(errs, gen.Errs...)
	}
	if !saved || !strings.Contains(fmt.Sprint(errs), "no provider found for int") {
		t.Fatalf("save during generation: saved=%v, errors=%v", saved, errs)
	}
}

// TestBodyEditDiagnosticPositions checks that a moved provider still points
// to its current declaration after reusing checked imports.
func TestBodyEditDiagnosticPositions(t *testing.T) {
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	const injector = `//go:build wireinject

package app
import ("example.com/di/model"; "github.com/goforj/wire")
func Init() int { wire.Build(model.New, wire.Value("ok")); return 0 }
`
	const dep = "package model\nfunc pad() int { return 1 }\nfunc New(s string) int {return len(s)}\n"
	write("model/model.go", dep)
	write("wire.go", injector)
	checkDeclarationEdit(t, root, env, ".", "Init", "", "")
	write("model/model.go", strings.Replace(dep, "return 1", "\n\nreturn 2", 1))
	write("wire.go", strings.Replace(injector, "Init", "Next", 1))
	checkDeclarationEdit(t, root, env, ".", "Next", "", "")
	write("wire.go", strings.Replace(injector, `, wire.Value("ok")`, "", 1))
	checkDeclarationEdit(t, root, env, ".", "Init", "1", "model.go:5:6")
}

// TestDeclarationCachedImporters checks that editing a method invalidates all
// aliases that reach it. Unrelated packages remain available for both patterns.
func TestDeclarationCachedImporters(t *testing.T) {
	root, write := declarationFixture(t)
	const domain = "package domain\ntype Key int\nfunc (Key) Name() string {return \"id\"}\n"
	write("stable/stable.go", "package stable\ntype Token int\nfunc New() Token {return 1}\n")
	write("model/model.go", `package model
import ("example.com/di/domain"; "example.com/di/stable")
type Key = domain.Key
func Provide(t stable.Token) Key {return Key(t)}
`)
	const app = `//go:build wireinject

package app
import ("github.com/goforj/wire"; "example.com/di/model"; "example.com/di/stable")
type Named interface {Name() string}
func Init() Named {
	wire.Build(model.Provide, stable.New, wire.Bind(new(Named),new(model.Key)))
	return nil
}
`
	for _, pattern := range []string{"./app", "./..."} {
		t.Run(pattern, func(t *testing.T) {
			env := declarationCacheEnv(t)
			write("domain/key.go", domain)
			check := func(name, reuse, want string) {
				t.Helper()
				write("app/wire.go", strings.Replace(app, "Init()", name+"()", 1))
				checkDeclarationEdit(t, root, env, pattern, name, reuse, want)
			}
			check("Start", "", "")
			check("Rename", "3", "")
			write("domain/key.go", strings.Replace(domain, "int", "int64", 1))
			check("Resized", "1", "")
			check("Later", "3", "")
			write("domain/key.go", strings.Replace(domain, "Name()", "Other()", 1))
			check("Broken", "1", "does not implement")
			write("domain/key.go", domain)
			// A failed edit cannot evict the unaffected stable package.
			check("Fixed", "1", "")
		})
	}
}

// TestDeclarationWildcardVendor guards a Go wildcard exception. The vendor
// directory itself can contain a package, even if its children are excluded.
func TestDeclarationWildcardVendor(t *testing.T) {
	root, write := declarationFixture(t)
	env := declarationCacheEnv(t)
	write("app/wire.go", `//go:build wireinject

package app
import "github.com/goforj/wire"
func Init() int { wire.Build(wire.Value(1)); return 0 }
`)
	write("lib/other.go", "package lib\n")
	check := func(wantErr bool) {
		t.Helper()
		gens, errs := Generate(t.Context(), root, env, []string{"./..."}, nil)
		if wantErr {
			if !strings.Contains(fmt.Sprint(errs), "undefined: missing") {
				t.Fatalf("wildcard skipped package named vendor: %v", errs)
			}
		} else if len(errs) != 0 || len(gens) != 2 || len(gens[0].Errs) > 0 || len(gens[1].Errs) > 0 {
			t.Fatalf("unexpected wildcard results: %+v, %v", gens, errs)
		}
	}
	check(false)
	check(false)
	write("lib/vendor/child/bad.go", "package child\nvar X = missing\n")
	check(false)
	check(false)
	write("lib/vendor/vendor.go", "package vendor\nvar X = missing\n")
	check(true)
	check(true)
}
