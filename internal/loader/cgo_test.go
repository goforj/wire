package loader

import (
	"errors"
	"go/build"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// TestSWIGSelection protects bindings added without a change to a Go file.
// File discovery must work even on machines without a SWIG executable.
func TestSWIGSelection(t *testing.T) {
	for _, suffix := range []string{".swig", ".swigcxx"} {
		t.Run(suffix, func(t *testing.T) {
			l := sourceFixture(t)
			m := l.meta["example.org/dep"]
			before, ok := statDiscoveryDir(m.Dir, false)
			if !ok {
				t.Fatal("could not capture the initial directory")
			}
			writeTestFile(t, filepath.Join(m.Dir, "binding"+suffix), "%module binding\n")
			if matchesDiscoveryDir(&before) {
				t.Fatal("adding a binding left the cache valid")
			}
			graph := moduleGraph{build: build.Default}
			graph.build.CgoEnabled = true
			selected := &packageMeta{ImportPath: m.ImportPath, Dir: m.Dir, DepOnly: true, Module: &goListModule{Path: m.ImportPath}}
			if err := graph.dependencyFiles(selected); err != nil || !selected.needsGeneratedGo() {
				t.Fatalf("native files missing: %+v, %v", selected, err)
			}
			l.meta[m.ImportPath] = selected
			if err := l.checkSourceGraph(); !errors.Is(err, errNative) {
				t.Fatalf("SWIG declarations bypassed native processing: %v", err)
			}
		})
	}
}

// TestNativeBuildDiagnostic keeps the compiler failure visible even when
// another package is missing its generated bindings as a result.
func TestNativeBuildDiagnostic(t *testing.T) {
	meta := map[string]*packageMeta{
		"example.org/lib": {ImportPath: "example.org/lib", CgoFiles: []string{"lib.go"}},
		"runtime/cgo":     {ImportPath: "runtime/cgo", CgoFiles: []string{"cgo.go"}, Error: &goListError{Err: "C compiler missing\n"}},
	}
	if err := prepareNativeSources(meta); err == nil || err.Error() != "-: C compiler missing" {
		t.Fatalf("lost compiler diagnostic: %v", err)
	}
	delete(meta, "runtime/cgo")
	if err := prepareNativeSources(meta); err == nil || err.Error() != "missing generated Go source for example.org/lib" {
		t.Fatalf("missing bindings: %v", err)
	}
}

// TestLocalCgoDiscovery preserves native constructors in automatic mode and
// keeps the package driver available to the explicitly selected custom mode.
func TestLocalCgoDiscovery(t *testing.T) {
	setting, err := exec.Command("go", "env", "CGO_ENABLED").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(setting)) != "1" {
		t.Skip("native cgo compiler is disabled")
	}
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/native\n\ngo 1.25\n")
	writeTestFile(t, filepath.Join(root, "native", "types.go"), "package native\n\ntype Value struct { Number int }\n")
	bridge := filepath.Join(root, "native", "bridge.go")
	writeTestFile(t, bridge, "package native\n\n/* static int value(void) { return 7; } */\nimport \"C\"\n\nfunc New() *Value { return &Value{Number: int(C.value())} }\n")
	writeTestFile(t, filepath.Join(root, "app", "app.go"), "package app\n\nimport \"example.com/native/native\"\n\nfunc Init() *native.Value { return native.New() }\n")
	req := PackageLoadRequest{WD: root, Env: os.Environ(), Patterns: []string{"./app"}, Mode: packages.LoadAllSyntax, Fset: token.NewFileSet()}
	cache, err := DiscoverGeneration[struct{}](t.Context(), req, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Discovery = cache.Discovery()
	if req.Discovery == nil || len(req.Discovery.meta["example.com/native/native"].CgoFiles) != 1 {
		t.Fatal("discovery lost cgo metadata")
	}
	for _, mode := range []Mode{ModeAuto, ModeCustom} {
		req.LoaderMode = mode
		result, err := LoadPackages(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if mode == ModeAuto && (result.Backend == ModeFallback || result.FallbackReason != FallbackReasonNone || !req.Discovery.stale.Load() || result.Discovery != cache.Discovery()) {
			t.Fatalf("automatic mode failed to replace the original selection: %#v", result)
		}
		if mode == ModeCustom && (result.Backend != ModeFallback || result.FallbackReason != FallbackReasonCustomUnsupported) {
			t.Fatalf("custom mode backend = %#v", result)
		}
		found := false
		for _, pkg := range collectGraph(result.Packages) {
			if len(pkg.Errors) != 0 {
				t.Fatalf("%s native package errors: %v", mode, pkg.Errors)
			}
			if pkg.PkgPath == "example.com/native/native" {
				found = pkg.Types.Scope().Lookup("New") != nil
			}
		}
		if !found {
			t.Fatalf("%s lost native constructor", mode)
		}
	}
	// A compiler outside the supported set can keep generation uncached.
	// Otherwise the second request must use the entire compiled selection.
	if cache.path != "" {
		if err := cache.Store([]struct{}{{}}); err != nil {
			t.Fatal(err)
		}
		repeat, err := DiscoverGeneration[struct{}](t.Context(), req, "test", nil)
		if err != nil || !repeat.reused || len(repeat.Results) != 1 || repeat.inputs.Bindings == nil {
			t.Fatalf("lost verified native output: %v", err)
		}
	}
	// Native declarations can depend on headers absent from the Go file set.
	if _, ok := captureInputs(t.Context(), goListRequest{WD: root, Env: os.Environ()}, req.Discovery.meta); ok {
		t.Fatal("native graph reused a Go-only input manifest")
	}
	writeTestFile(t, bridge, "package native\n\n/* #include \"wire_missing_header.h\" */\nimport \"C\"\n")
	req.LoaderMode, req.Discovery, req.FreshDiscovery = ModeAuto, nil, true
	if _, err := LoadPackages(t.Context(), req); err == nil || !strings.Contains(err.Error(), "wire_missing_header.h") || strings.HasSuffix(err.Error(), "\n") {
		t.Fatalf("missing native header: %v", err)
	}
}

// TestCompilerRelease covers drivers that print build configuration before
// the version that identifies the compiler actually processing the bindings.
func TestCompilerRelease(t *testing.T) {
	for _, tc := range []struct{ report, want string }{
		{"clang version 17.0.1\nTarget: aarch64\n", "clang version 17.0.1"},
		{"Configured with: probe version 9.1\nclang version 17.0.2\n", "clang version 17.0.2"},
		{"probe version selected\ngcc version 12.2.0 (Debian 12)\n", "gcc version 12.2.0 (Debian 12)"},
		{"gcc version 15.0.0 (experimental)", ""},
		{"unknown version", ""},
	} {
		if got := compilerRelease(tc.report); got != tc.want {
			t.Errorf("compilerRelease(%q) = %q, want %q", tc.report, got, tc.want)
		}
	}
}

// TestNativeFingerprint verifies that removed build artifacts and new
// untracked tool inputs force another native build before reuse.
func TestNativeFingerprint(t *testing.T) {
	dir := t.TempDir()
	compiler, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	generated := filepath.Join(t.TempDir(), "generated")
	header := filepath.Join(dir, "size.h")
	writeTestFile(t, generated, "package native\n")
	writeTestFile(t, header, "#define SIZE 1\n")
	b := nativeInputs{CC: compiler, Local: map[string]bool{dir: true}, Generated: []string{generated}}
	original := b.digest()
	if original == "" {
		t.Fatal("failed to record native inputs")
	}
	writeTestFile(t, header, "#define SIZE 2\n")
	if b.digest() == original {
		t.Fatal("missed same-size header edit")
	}
	writeTestFile(t, header, "#define SIZE 1\n")
	if b.digest() != original {
		t.Fatal("restored header did not restore digest")
	}
	for _, file := range []string{"bridge.cc", "native.f", "example.swig"} {
		path := filepath.Join(dir, file)
		writeTestFile(t, path, "")
		if b.digest() != "" {
			t.Fatalf("accepted untracked compiler for %s", file)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(generated); err != nil {
		t.Fatal(err)
	}
	if b.digest() != "" {
		t.Fatal("accepted a missing generated Go file")
	}
}

// TestHashNativeInput checks that streaming preserves the existing cache
// fingerprint across buffer boundaries and fails on unreadable inputs.
func TestHashNativeInput(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "large.c")
	writeTestFile(t, file, strings.Repeat("/* native source */\n", 5000))
	var want, got strings.Builder
	if err := hashMetaFiles(&want, []string{file}, true); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32<<10)
	if err := hashNativeInput(&got, file, buf); err != nil {
		t.Fatal(err)
	}
	if got.String() != want.String() {
		t.Fatal("streamed fingerprint differs from the original file hash")
	}
	for _, path := range []string{dir, filepath.Join(dir, "missing.h")} {
		if err := hashNativeInput(&got, path, buf); err == nil {
			t.Fatalf("accepted unreadable native input %s", path)
		}
	}
}

// TestNativeCacheEligibility keeps opaque tool inputs out of the saved
// selection and verifies that switching the compiler forces another check.
func TestNativeCacheEligibility(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		t.Skip("compiler fixture uses a POSIX shell")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src", "runtime", "cgo"), 0755); err != nil {
		t.Fatal(err)
	}
	compiler := filepath.Join(root, "cc")
	if err := os.WriteFile(compiler, []byte("#!/bin/sh\n[ \"$1\" = '-###' ] || exit 1\necho \"clang version $RELEASE\" >&2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	t.Setenv("RELEASE", "1.0")
	t.Setenv("GODEBUG", "")
	req := goListRequest{WD: root, Env: os.Environ(), active: goEnvironment{GOROOT: root, CC: "cc"}}
	file := filepath.Join(root, "bridge.go")
	writeTestFile(t, file, "package app\nimport \"C\"\n")
	pkg := packageMeta{Dir: root, ImportPath: "example.org/app", CgoFiles: []string{file}}
	capture := func(r goListRequest, m packageMeta) *nativeInputs {
		t.Helper()
		var in discoveryInputs
		if !in.captureBindings(t.Context(), r, map[string]*packageMeta{m.ImportPath: &m}) {
			return nil
		}
		return in.Bindings
	}
	before := capture(req, pkg)
	if before == nil || !before.sameSources(capture(req, pkg)) {
		t.Fatal("could not verify stable native sources")
	}
	if got := capture(req, packageMeta{CgoFiles: []string{file}, Dir: root, CgoPkgConfig: []string{"lib"}}); got != nil {
		t.Fatal("cached pkg-config selection")
	}
	if got := capture(req, packageMeta{CgoFiles: []string{file}, Dir: root, EmbedPatterns: []string{"data/*"}}); got != nil {
		t.Fatal("cached embedded inputs")
	}
	if got := capture(req, packageMeta{SwigFiles: []string{"api.swig"}}); got != nil {
		t.Fatal("cached SWIG selection")
	}
	if got := capture(req, packageMeta{Error: &goListError{Err: "invalid package"}}); got != nil {
		t.Fatal("cached failed selection")
	}
	for _, env := range []goEnvironment{{CC: "cc", launcher: true}, {CC: "cc", GOFLAGS: "-a"}, {CC: compiler}, {CC: "gcc"}} {
		r := req
		r.active = env
		r.active.GOROOT = root
		if capture(r, pkg) != nil {
			t.Fatalf("unverified build settings accepted: %+v", env)
		}
	}
	req.Env = append(os.Environ(), "RELEASE=2.0")
	after := capture(req, pkg)
	if after == nil || after.sameSources(before) {
		t.Fatal("compiler switch kept the previous bindings")
	}
}
