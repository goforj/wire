package wire

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/goforj/wire/internal/cachepolicy"
	"golang.org/x/tools/go/packages"
)

// TestIsLocalWirePackage distinguishes mutable local sources from versioned dependencies.
func TestIsLocalWirePackage(t *testing.T) {
	root := t.TempDir()
	tooling, sibling := filepath.Join(root, "tooling"), filepath.Join(root, "sibling")
	for _, dir := range []string{tooling, sibling} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name string
		pkg  *packages.Package
		want bool
	}{
		{"nil", nil, false},
		{"no files", &packages.Package{}, false},
		{"current module", &packages.Package{GoFiles: []string{filepath.Join(tooling, "p.go")}}, true},
		{"workspace sibling", &packages.Package{GoFiles: []string{filepath.Join(sibling, "p.go")}, Module: &packages.Module{Main: true, Dir: sibling}}, true},
		{"filesystem replacement", &packages.Package{GoFiles: []string{filepath.Join(sibling, "p.go")}, Module: &packages.Module{Replace: &packages.Module{Dir: sibling}}}, true},
		{"versioned replacement", &packages.Package{GoFiles: []string{filepath.Join(sibling, "p.go")}, Module: &packages.Module{Replace: &packages.Module{Dir: sibling, Version: "v1.2.3"}}}, false},
		{"versioned dependency", &packages.Package{GoFiles: []string{filepath.Join(sibling, "p.go")}, Module: &packages.Module{Dir: sibling, Version: "v1.2.3"}}, false},
		{"outside module directory", &packages.Package{GoFiles: []string{filepath.Join(root, "sibling-other", "p.go")}, Module: &packages.Module{Main: true, Dir: sibling}}, false},
		{"incomplete module metadata", &packages.Package{GoFiles: []string{filepath.Join(sibling, "p.go")}, Module: &packages.Module{Main: true}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isLocalWirePackage(tooling, tt.pkg); got != tt.want {
				t.Fatalf("isLocalWirePackage = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestOutputCacheEnabled(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		env  []string
		want bool
	}{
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
			if got := outputCacheEnabled(ctx, t.TempDir(), tt.env); got != tt.want {
				t.Fatalf("outputCacheEnabled(..., %v) = %v, want %v", tt.env, got, tt.want)
			}
		})
	}
}

func TestOutputCacheKeyDefaultModTimeIgnoresContentOnlyChangeWithSameMetadata(t *testing.T) {
	restore := cachepolicy.SetForTest(cachepolicy.ModeMTime)
	defer restore()

	wd := t.TempDir()
	if err := os.WriteFile(filepath.Join(wd, "go.mod"), []byte("module example.com/app\n\ngo 1.19\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	goFile := filepath.Join(wd, "wire.go")
	if err := os.WriteFile(goFile, []byte("package app\n\nfunc Init() string { return \"one\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(goFile)
	if err != nil {
		t.Fatal(err)
	}
	root := &packages.Package{
		PkgPath: "example.com/app",
		GoFiles: []string{goFile},
	}

	first, _, err := outputCacheKey(wd, &GenerateOptions{}, root)
	if err != nil {
		t.Fatalf("outputCacheKey(first) error = %v", err)
	}

	if err := os.WriteFile(goFile, []byte("package app\n\nfunc Init() string { return \"two\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(goFile, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	second, _, err := outputCacheKey(wd, &GenerateOptions{}, root)
	if err != nil {
		t.Fatalf("outputCacheKey(second) error = %v", err)
	}

	if first != second {
		t.Fatalf("default mod-time output cache key changed: %q != %q", first, second)
	}
}

func TestOutputCacheKeyContentModeDetectsContentOnlyChangeWithSameMetadata(t *testing.T) {
	wd := t.TempDir()
	if err := os.WriteFile(filepath.Join(wd, "go.mod"), []byte("module example.com/app\n\ngo 1.19\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	goFile := filepath.Join(wd, "wire.go")
	if err := os.WriteFile(goFile, []byte("package app\n\nfunc Init() string { return \"one\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(goFile)
	if err != nil {
		t.Fatal(err)
	}
	root := &packages.Package{
		PkgPath: "example.com/app",
		GoFiles: []string{goFile},
	}
	restore := cachepolicy.SetForTest(cachepolicy.ModeContent)
	defer restore()

	first, _, err := outputCacheKey(wd, &GenerateOptions{}, root)
	if err != nil {
		t.Fatalf("outputCacheKey(first) error = %v", err)
	}

	if err := os.WriteFile(goFile, []byte("package app\n\nfunc Init() string { return \"two\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(goFile, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	second, _, err := outputCacheKey(wd, &GenerateOptions{}, root)
	if err != nil {
		t.Fatalf("outputCacheKey(second) error = %v", err)
	}

	if first == second {
		t.Fatalf("content-based output cache key did not change")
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
	env := append(os.Environ(), "GOFLAGS=-mod=mod", "WIRE_CACHE_DIR="+t.TempDir(), "WIRE_LOADER_ARTIFACTS=1", "WIRE_OUTPUT_CACHE=1")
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
		_, _, _, hit := prepareGenerateOutputCache(context.Background(), wd, env, patterns, &GenerateOptions{})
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
	candidates, _, _, hit := prepareGenerateOutputCache(context.Background(), wd, env, patterns, &GenerateOptions{})
	if !hit || len(candidates) != 1 {
		t.Fatal("expected one cached injector after the body edit")
	}
	for _, candidate := range candidates {
		entry, ok := readOutputCache(candidate.path)
		if !ok || len(entry.Dependencies) == 0 || !slices.Equal(entry.Dependencies, candidate.dependencies) {
			t.Fatal("a subsequent build would reparse the edited dependency")
		}
		if err := os.Truncate(candidate.path, 8); err != nil {
			t.Fatal(err)
		}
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

// TestDependencyFingerprint checks that only named function and method bodies are elided.
func TestDependencyFingerprint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "provider.go")
	files := []string{path}
	const src = `package p
type T int
// M provides a method body that Wire never copies.
func (t T) M() int { return 1 }
var Set = NewSet(A)
var F = func() int { return 2 }
`
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := fingerprintDependencies(files, nil); !os.IsNotExist(err) {
		t.Fatalf("missing dependency: %v", err)
	}
	write(src)
	prev, hit, err := fingerprintDependencies(files, nil)
	if err != nil || hit {
		t.Fatalf("initial fingerprint: hit %t, err %v", hit, err)
	}
	for _, tc := range []struct {
		from, to string
		hit      bool
	}{
		{"return 1", "return 1", true},
		{"return 1", "f := func() int { return 3 }; return f()", true},
		{"M()", "M(x int)", false},
		{"NewSet(A)", "NewSet(B)", false},
		{"return 2", "return 3", false},
		{"type T int", "type T int64", false},
	} {
		write(strings.Replace(src, tc.from, tc.to, 1))
		if _, hit, err := fingerprintDependencies(files, prev); err != nil || hit != tc.hit {
			t.Errorf("%s: hit %t, err %v", tc.to, hit, err)
		}
	}
	write(src + "func broken(")
	if _, _, err := fingerprintDependencies(files, prev); err == nil {
		t.Error("accepted malformed dependency")
	}
}

// TestOutputCacheGeneratorUpgrade prevents a previously successful generation from hiding new validation errors.
func TestOutputCacheGeneratorUpgrade(t *testing.T) {
	wd := t.TempDir()
	root := &packages.Package{PkgPath: "example.com/app"}
	key := func(version string) string {
		t.Helper()
		info := &debug.BuildInfo{Main: debug.Module{Path: "github.com/goforj/wire", Version: version}}
		k, _, err := outputCacheKeyForGenerator(wd, &GenerateOptions{}, root, generatorVersion(info))
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(wd, k)
	}
	old := key("v1.4.0")
	if err := writeOutputCache(old, &outputCacheEntry{Version: outputCacheVersion, Content: []byte("func Init() {}")}); err != nil {
		t.Fatal(err)
	}
	if _, hit := readOutputCache(key("v1.4.0")); !hit {
		t.Fatal("unchanged generator missed cached output")
	}
	if _, hit := readOutputCache(key("v1.4.1")); hit {
		t.Fatal("new generator reused stale output")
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
