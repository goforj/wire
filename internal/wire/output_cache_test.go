package wire

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/goforj/wire/internal/cachepolicy"
)

// TestOutputCacheEnabled protects both cache opt-outs and explicit loader modes.
func TestOutputCacheEnabled(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		want bool
	}{
		{
			name: "forced fallback",
			env:  []string{"WIRE_LOADER_MODE=fallback"},
			want: false,
		},
		{
			name: "enabled with artifacts",
			env:  []string{"WIRE_LOADER_ARTIFACTS=1"},
			want: true,
		},
		{
			name: "disabled without artifacts",
			env:  []string{"WIRE_LOADER_ARTIFACTS=0"},
			want: false,
		},
		{
			name: "disabled by dedicated env",
			env:  []string{"WIRE_LOADER_ARTIFACTS=1", "WIRE_OUTPUT_CACHE=0"},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := outputCacheEnabled(tt.env); got != tt.want {
				t.Fatalf("outputCacheEnabled(..., %v) = %v, want %v", tt.env, got, tt.want)
			}
		})
	}
}

// TestGenerateDependencyBodyEdit compares a warm hit with regeneration and
// protects helpers copied from the injector file into the generated source.
func TestGenerateDependencyBodyEdit(t *testing.T) {
	repo, err := importBenchRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	const module = "github.com/goforj/wire"
	wd := createImportBenchFixture(t, 1, module, repo)
	// Let Go align the benchmark fixture's minimum version with the local module.
	dir := t.TempDir()
	env := append(os.Environ(), "GOFLAGS=-mod=mod", "WIRE_CACHE_DIR="+dir, "WIRE_LOADER_ARTIFACTS=1", "WIRE_OUTPUT_CACHE=1")
	patterns := []string{"."}
	generate := func(env []string) []byte {
		t.Helper()
		results, errs := Generate(context.Background(), wd, env, patterns, nil)
		if len(errs) != 0 || len(results) != 1 || len(results[0].Errs) != 0 {
			t.Fatalf("Generate: %v, %v", errs, results)
		}
		return results[0].Content
	}
	check := func(wantHit bool) {
		t.Helper()
		cache := prepareGenerateOutputCache(context.Background(), wd, env, patterns, &GenerateOptions{})
		hit := cache != nil && len(cache.Results) == 1
		if hit != wantHit {
			t.Fatalf("cache hit = %t, want %t", hit, wantHit)
		}
		got := generate(env)
		want := generate(append(env, "WIRE_OUTPUT_CACHE=0"))
		if !bytes.Equal(got, want) {
			t.Fatalf("cached output differs from regeneration:\n%s\nwant:\n%s", got, want)
		}
	}
	generate(env)
	writeImportBenchDepFile(t, filepath.Dir(wd), 0, "body")
	check(true)
	entries, err := filepath.Glob(filepath.Join(dir, "output-cache", "*.gob"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("want one cached request, got %v, %v", entries, err)
	}
	data, err := os.ReadFile(entries[0])
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)/2] ^= 1
	if err := os.WriteFile(entries[0], data, 0600); err != nil {
		t.Fatal(err)
	}
	check(false)
	check(true)
	if err := os.Truncate(entries[0], 8); err != nil {
		t.Fatal(err)
	}
	check(false)
	check(true)
	writeImportBenchDepFile(t, filepath.Dir(wd), 0, "shape")
	check(false)
	helper := strings.Replace(importBenchWireFile(1, module), "return &App{}", "return new(App)", 1)
	if err := os.WriteFile(filepath.Join(wd, "wire.go"), []byte(helper), 0o644); err != nil {
		t.Fatal(err)
	}
	check(false)
	check(true)
}

// TestGenerateSameMetadataEdit prevents an editor that preserves timestamps
// from leaving an old injector body in either cache mode.
func TestGenerateSameMetadataEdit(t *testing.T) {
	repo, err := importBenchRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	const module = "github.com/goforj/wire"
	for _, mode := range []string{cachepolicy.ModeMTime, cachepolicy.ModeContent} {
		t.Run(mode, func(t *testing.T) {
			defer cachepolicy.SetForTest(mode)()
			wd := createImportBenchFixture(t, 1, module, repo)
			path := filepath.Join(wd, "wire.go")
			env := append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_OUTPUT_CACHE=1", "WIRE_LOADER_ARTIFACTS=1")
			gen := func() []byte {
				results, errs := Generate(t.Context(), wd, env, []string{"."}, nil)
				if len(errs) > 0 || len(results) != 1 || len(results[0].Errs) > 0 {
					t.Fatalf("generation failed: %v, %v", errs, results)
				}
				return results[0].Content
			}
			before := gen()
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, bytes.ReplaceAll(src, []byte("provideApp"), []byte("provideAPI")), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if after := gen(); bytes.Equal(before, after) || !bytes.Contains(after, []byte("provideAPI")) {
				t.Fatalf("returned stale output: %s", after)
			}
		})
	}
}

// TestExecutableIdentity checks local rebuilds with identical file names and sizes.
func TestExecutableIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire")
	if _, err := executableIdentity(path); err == nil {
		t.Fatal("missing binary returned a cache identity")
	}
	build := func(content string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		id, err := executableIdentity(path)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	before := build("old")
	if before != build("old") || before == build("new") {
		t.Fatal("binary identity must track executable contents")
	}
}

// TestGeneratorVersionFallback requires a binary fingerprint for builds without a reliable version.
func TestGeneratorVersionFallback(t *testing.T) {
	if generatorVersion(nil) != "" {
		t.Fatal("missing build info should use the executable")
	}
	for _, version := range []string{"", "(devel)", "v1.4.0+dirty"} {
		if generatorVersion(&debug.BuildInfo{Main: debug.Module{Version: version}}) != "" {
			t.Fatalf("version %q should use the executable", version)
		}
	}
}

// TestGenerateProviderSnapshot keeps a successful, compilable injector from
// selecting the wrong constructor after an editor save or symlink retarget.
func TestGenerateProviderSnapshot(t *testing.T) {
	repo, err := importBenchRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	const providers = `package dep
import "github.com/goforj/wire"
func Original() int { return 1 }
func Updated() int { return 2 }
var Set = wire.NewSet(Original)
`
	edited := strings.Replace(providers, "NewSet(Original)", "NewSet(Updated)", 1)
	for _, scenario := range []string{"save", "undo", "deferred", "symlink", "outside", "replacement"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			app := filepath.Join(root, "app")
			dir := filepath.Join(app, "dep")
			mod := fmt.Sprintf(`module example.org/app

go 1.25.0

require github.com/goforj/wire v0.0.0
replace github.com/goforj/wire => %q
`, filepath.ToSlash(repo))
			if scenario == "replacement" {
				dir = filepath.Join(root, "dep")
				mod += "require example.org/app/dep v0.0.0\nreplace example.org/app/dep => ../dep\n"
			}
			writeAppShapeFile(t, filepath.Join(app, "go.mod"), mod)
			writeAppShapeFile(t, filepath.Join(app, "wire.go"), `//go:build wireinject

package app
import (
	"example.org/app/dep"
	"github.com/goforj/wire"
)
func Build() int { wire.Build(dep.Set); return 0 }
`)
			env := append(os.Environ(),
				"GOWORK=off", "GOENV=off", "GOFLAGS=-mod=mod", "WIRE_CACHE_DIR="+t.TempDir(),
				"WIRE_LOADER_MODE=auto", "WIRE_OUTPUT_CACHE=1", "WIRE_LOADER_ARTIFACTS=1")
			var onEvent func(string)
			check := func(want string, hit bool) {
				t.Helper()
				reused := false
				ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
					if onEvent != nil {
						onEvent(label)
					}
					if label == "generate.output_cache=hit" {
						reused = true
					}
				})
				results, errs := Generate(ctx, app, env, []string{"."}, nil)
				if len(errs) != 0 || len(results) != 1 || len(results[0].Errs) != 0 {
					t.Fatalf("generation failed: %v, %v", errs, results)
				}
				if !bytes.Contains(results[0].Content, []byte("dep."+want+"()")) || reused != hit {
					t.Errorf("want %s (hit=%v), got hit=%v\n%s", want, hit, reused, results[0].Content)
				}
			}
			if scenario == "symlink" || scenario == "outside" || scenario == "replacement" {
				point := func(name, source string) {
					t.Helper()
					target := filepath.Join(filepath.Dir(dir), name)
					if scenario == "outside" {
						target = filepath.Join(root, name)
					}
					writeAppShapeFile(t, filepath.Join(target, "dep.go"), source)
					if scenario == "replacement" {
						writeAppShapeFile(t, filepath.Join(target, "go.mod"), "module example.org/app/dep\n\ngo 1.25.0\n")
					}
					if err := os.Symlink(target, dir); err != nil {
						t.Skipf("symlinks unavailable: %v", err)
					}
				}
				point("first", providers)
				check("Original", false)
				check("Original", true)
				if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
				point("second", edited)
				check("Updated", false)
				check("Updated", true)
				// An edit through the link must retain the local package identity
				// after Wire restores the cached package graph.
				writeAppShapeFile(t, filepath.Join(dir, "dep.go"), providers)
				check("Original", false)
				check("Original", true)
				return
			}
			file := filepath.Join(dir, "dep.go")
			writeAppShapeFile(t, file, providers)
			if scenario == "deferred" {
				// Editing only the injector defers the provider read until
				// generation. A save at that point must prevent publication.
				check("Original", false)
				injector := filepath.Join(app, "wire.go")
				src, err := os.ReadFile(injector)
				if err != nil {
					t.Fatal(err)
				}
				writeAppShapeFile(t, injector, string(src)+"\n")
				onEvent = func(label string) {
					if label == "generate.output_cache=miss" {
						writeAppShapeFile(t, file, edited)
					}
				}
				check("Updated", false)
				onEvent = nil
				writeAppShapeFile(t, file, providers)
				check("Original", false)
				check("Original", true)
				return
			}
			saved, undone := false, false
			onEvent = func(label string) {
				switch label {
				case "generate.output_cache=miss":
					writeAppShapeFile(t, file, edited)
					saved = true
				case "generate.loader=declarations":
					if scenario == "undo" {
						writeAppShapeFile(t, file, providers)
						undone = true
					}
				}
			}
			check("Original", false)
			onEvent = nil
			if !saved || undone != (scenario == "undo") {
				t.Fatal("did not interleave the edit with generation")
			}
			if !undone {
				check("Updated", false)
				writeAppShapeFile(t, file, providers)
			}
			check("Original", undone)
			check("Original", true)
		})
	}
}

// TestGenerateConsecutiveEdits requires earlier edits to survive a later edit
// in another package without re-listing an unchanged import graph.
func TestGenerateConsecutiveEdits(t *testing.T) {
	repo, err := importBenchRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	const module = "github.com/goforj/wire"
	wd := createImportBenchFixture(t, 2, module, repo)
	dir := t.TempDir()
	env := append(os.Environ(), "GOWORK=off", "GOENV=off", "GOFLAGS=-mod=mod", "WIRE_CACHE_DIR="+dir, "WIRE_LOADER_MODE=auto", "WIRE_LOADER_ARTIFACTS=1", "WIRE_OUTPUT_CACHE=1")
	check := func(want string, list, hit bool) {
		t.Helper()
		var listed, reused, declarations bool
		ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
			switch label {
			case "loader.discovery.golist.wall":
				listed = elapsed != 0
			case "generate.output_cache=hit":
				reused = true
			case "generate.loader=declarations":
				declarations = true
			}
		})
		results, errs := Generate(ctx, wd, env, []string{"."}, nil)
		if len(errs) > 0 || len(results) != 1 || len(results[0].Errs) > 0 || !strings.Contains(string(results[0].Content), want) {
			t.Fatalf("expected %q after edit: %v, %v", want, results, errs)
		}
		if listed != list || hit != reused || declarations == hit {
			t.Fatalf("listed=%t, hit=%t, declarations=%t, want list=%t and hit=%t", listed, reused, declarations, list, hit)
		}
	}
	check("dep0000.Provide()", true, false)
	check("dep0000.Provide()", false, true)
	src := strings.ReplaceAll(importBenchDepFile(0, "base"), "Provide", "Updated")
	writeAppShapeFile(t, filepath.Join(filepath.Dir(wd), "dep0000/dep.go"), src)
	wire := strings.ReplaceAll(importBenchWireFile(2, module), "dep0000.Provide", "dep0000.Updated")
	writeAppShapeFile(t, filepath.Join(wd, "wire.go"), wire)
	check("dep0000.Updated()", false, false)
	writeImportBenchDepFile(t, filepath.Dir(wd), 1, "shape")
	check("dep0000.Updated()", false, false)
	check("dep0000.Updated()", false, true)
	// Only the first and last use of an import change package membership.
	dir0 := filepath.Join(filepath.Dir(wd), "dep0000")
	const extra = "package dep0000\n\nimport \"example.com/importbench/dep0001\"\n\nvar _ *dep0001.T\n"
	writeAppShapeFile(t, filepath.Join(dir0, "other.go"), extra)
	check("dep0000.Updated()", true, false)
	updated := strings.Replace(src, "type T", "import \"example.com/importbench/dep0001\"\n\ntype T", 1)
	updated = strings.Replace(updated, "Updated()", "Updated(other *dep0001.T)", 1)
	writeAppShapeFile(t, filepath.Join(dir0, "dep.go"), updated)
	check("dep0000.Updated(t)", false, false)
	check("dep0000.Updated(t)", false, true)
	writeAppShapeFile(t, filepath.Join(dir0, "other.go"), "package dep0000\n")
	check("dep0000.Updated(t)", false, false)
	writeAppShapeFile(t, filepath.Join(dir0, "dep.go"), src)
	check("dep0000.Updated()", true, false)
	check("dep0000.Updated()", false, true)
	entries, err := filepath.Glob(filepath.Join(dir, "output-cache", "*.gob"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("edits should replace the original entry: %v, %v", entries, err)
	}
}

// TestGenerateWildcardInputs protects cached empty results and file selection
// when an initially inactive file or a newly created package joins the graph.
func TestGenerateWildcardInputs(t *testing.T) {
	repo, err := importBenchRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	app := createImportBenchFixture(t, 1, "github.com/goforj/wire", repo)
	root := filepath.Dir(app)
	env := append(os.Environ(), "GOWORK=off", "GOENV=off", "GOFLAGS=-mod=mod", "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_LOADER_MODE=auto", "WIRE_OUTPUT_CACHE=1", "WIRE_LOADER_ARTIFACTS=1")
	check := func(count int, hit bool, problem string) {
		t.Helper()
		reused := false
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			reused = reused || label == "generate.output_cache=hit"
		})
		results, errs := Generate(ctx, root, env, []string{"./..."}, nil)
		if hit != reused {
			t.Fatalf("cache hit=%t, want %t", reused, hit)
		}
		if problem != "" {
			if !strings.Contains(fmt.Sprint(errs), problem) {
				t.Fatalf("missing diagnostic %s: %v", problem, errs)
			}
			return
		}
		if len(errs) != 0 || len(results) != count {
			t.Fatalf("expected %d packages: %v, %v", count, results, errs)
		}
		for _, gen := range results {
			if len(gen.Errs) > 0 || (len(gen.Content) > 0) != strings.HasSuffix(gen.PkgPath, "/app") {
				t.Fatalf("wrong wildcard result for %s: %v", gen.PkgPath, gen.Errs)
			}
		}
	}
	inactive := filepath.Join(app, "inactive.go")
	const disabled = "//go:build disabled\n\npackage app\nvar Bad = missing\n"
	writeAppShapeFile(t, inactive, disabled)
	check(2, false, "")
	check(2, true, "")
	writeAppShapeFile(t, inactive, "package app\nvar Bad = missing\n")
	check(0, false, "missing")
	writeAppShapeFile(t, inactive, disabled)
	newFile := filepath.Join(root, "other/other.go")
	writeAppShapeFile(t, newFile, "package other\nvar Value = 3\n")
	check(3, false, "")
	check(3, true, "")
	writeAppShapeFile(t, newFile, "package other\nvar Value = unknown\n")
	check(0, false, "unknown")
	writeAppShapeFile(t, newFile, "package other\nvar Value = 4\n")
	check(3, false, "")
	if err := os.Remove(newFile); err != nil {
		t.Fatal(err)
	}
	check(2, false, "")
}

// TestGenerationCreatesOutput exercises the boundary between Generate and
// Commit. Only the expected output can appear without another Go listing.
func TestGenerationCreatesOutput(t *testing.T) {
	repo, err := importBenchRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	for _, pattern := range []string{".", "./..."} {
		t.Run(pattern, func(t *testing.T) {
			wd := createImportBenchFixture(t, 1, "github.com/goforj/wire", repo)
			opts := &GenerateOptions{}
			if pattern == "./..." {
				wd = filepath.Dir(wd)
				opts.PrefixOutputFile = "custom_"
			}
			env := append(os.Environ(), "GOWORK=off", "GOENV=off", "GOFLAGS=-mod=mod", "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_LOADER_MODE=auto", "WIRE_OUTPUT_CACHE=1", "WIRE_LOADER_ARTIFACTS=1")
			generate := func(hit, wantList bool) GenerateResult {
				t.Helper()
				var listed, reused bool
				ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
					listed = listed || label == "loader.discovery.golist.wall" && elapsed > 0
					reused = reused || label == "generate.output_cache=hit"
				})
				results, errs := Generate(ctx, wd, env, []string{pattern}, opts)
				if len(errs) != 0 || reused != hit || listed != wantList {
					t.Fatalf("expected hit=%t listed=%t, got hit=%t listed=%t errors=%v", hit, wantList, reused, listed, errs)
				}
				for _, result := range results {
					if len(result.Content) > 0 {
						return result
					}
				}
				t.Fatal("missing injector")
				return GenerateResult{}
			}
			first := generate(false, true)
			generate(true, false) // diff leaves the output absent.
			if err := first.Commit(); err != nil {
				t.Fatal(err)
			}
			if next := generate(true, false); !bytes.Equal(first.Content, next.Content) {
				t.Fatal("generation changed after writing its own output")
			}
			// Repeated diffs leave the first injector on disk across multiple edits.
			var edited GenerateResult
			for _, name := range []string{"InitializeOne", "InitializeTwo"} {
				src := strings.Replace(importBenchWireFile(1, "github.com/goforj/wire"), "Initialize", name, 1)
				writeAppShapeFile(t, filepath.Join(filepath.Dir(first.OutputPath), "wire.go"), src)
				edited = generate(false, false)
				if next := generate(true, false); !bytes.Equal(edited.Content, next.Content) || !bytes.Contains(next.Content, []byte(name)) {
					t.Fatalf("diff returned stale output for %s", name)
				}
			}
			if err := edited.Commit(); err != nil {
				t.Fatal(err)
			}
			generate(true, false)

			extra := filepath.Join(filepath.Dir(first.OutputPath), "extra.go")
			writeAppShapeFile(t, extra, "package app\nconst Added = 1\n")
			generate(false, true)
			generate(true, false)
			if err := os.Remove(extra); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(first.OutputPath); err != nil {
				t.Fatal(err)
			}
			generate(false, true)
			writeAppShapeFile(t, first.OutputPath, "package app\nvar Bad = doesNotExist\n")
			_, errs := Generate(t.Context(), wd, env, []string{pattern}, opts)
			if !strings.Contains(fmt.Sprint(errs), "doesNotExist") {
				t.Fatalf("accepted a new active file at the output path: %v", errs)
			}
		})
	}
}

// TestGeneratedBuildConstraint protects diagnostics when a custom header
// makes the generated injector active alongside the original declaration.
func TestGeneratedBuildConstraint(t *testing.T) {
	repo, err := importBenchRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	wd := createImportBenchFixture(t, 1, "github.com/goforj/wire", repo)
	env := append(os.Environ(), "GOWORK=off", "GOENV=off", "GOFLAGS=-mod=mod", "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_LOADER_MODE=auto", "WIRE_OUTPUT_CACHE=1", "WIRE_LOADER_ARTIFACTS=1")
	opts := &GenerateOptions{Header: []byte("//go:build wireinject\n\n")}
	results, errs := Generate(t.Context(), wd, env, []string{"."}, opts)
	if len(errs) != 0 || len(results) != 1 || len(results[0].Content) == 0 {
		t.Fatalf("initial generation: %v, %v", errs, results)
	}
	if err := results[0].Commit(); err != nil {
		t.Fatal(err)
	}
	_, errs = Generate(t.Context(), wd, env, []string{"."}, opts)
	if !strings.Contains(fmt.Sprint(errs), "redeclared") {
		t.Fatalf("expected duplicate declaration after the custom header activated the output: %v", errs)
	}
}
