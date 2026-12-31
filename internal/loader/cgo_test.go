package loader

import (
	"errors"
	"go/build"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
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
		if mode == ModeAuto && (result.Backend == ModeFallback || result.FallbackReason != FallbackReasonNone || !req.Discovery.stale.Load()) {
			t.Fatalf("automatic mode used a fallback or cached native inputs: %#v", result)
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
	// Native declarations can depend on headers absent from the Go file set.
	if _, ok := captureInputs(goListRequest{WD: root, Env: os.Environ()}, req.Discovery.meta); ok {
		t.Fatal("native graph reused a Go-only input manifest")
	}
	writeTestFile(t, bridge, "package native\n\n/* #include \"wire_missing_header.h\" */\nimport \"C\"\n")
	req.LoaderMode, req.Discovery, req.FreshDiscovery = ModeAuto, nil, true
	if _, err := LoadPackages(t.Context(), req); err == nil || !strings.Contains(err.Error(), "wire_missing_header.h") || strings.HasSuffix(err.Error(), "\n") {
		t.Fatalf("missing native header: %v", err)
	}
}
