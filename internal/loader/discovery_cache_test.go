package loader

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/goforj/wire/internal/cachepolicy"
)

// TestSourceInput checks which edits require a new package list and which
// only invalidate the generated output.
func TestSourceInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pkg.go")
	const src = `//go:build linux
package example
import "fmt"
type T int
func (t T) M() string { return fmt.Sprint("before") }
var Set = NewSet(A)
var F = func() int { return 2 }
`
	f := sourceInput{Path: path, Role: dependency}
	if f.check() != rediscover {
		t.Fatal("missing source reused cached metadata")
	}
	writeTestFile(t, path, src)
	if f.check() != regenerate || f.check() != unchanged {
		t.Fatal("failed to record original input")
	}
	for _, tc := range []struct {
		from, to string
		want     cacheState
	}{
		{"linux", "darwin", rediscover},
		{"example", "renamed", rediscover},
		{"fmt", "strings", rediscover},
		{"before", "after", refresh},
		{"M()", "M(x int)", regenerate},
		{"NewSet(A)", "NewSet(B)", regenerate},
		{"return 2", "return 3", regenerate},
		{"type T int", "type T int64", regenerate},
		{"type T int", "func broken(", rediscover},
	} {
		writeTestFile(t, path, strings.Replace(src, tc.from, tc.to, 1))
		current := f
		if got := current.check(); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.to, got, tc.want)
		}
		if tc.want != rediscover && current.check() != unchanged {
			t.Errorf("%s: repeated change", tc.to)
		}
	}
}

// TestDiscoveryDirDetectsFileSetChange covers newly created package inputs.
func TestDiscoveryDirDetectsFileSetChange(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, ok := statDiscoveryDir(dir, false)
	if !ok {
		t.Fatalf("statDiscoveryDir(%q) failed", dir)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte("package example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if matchesDiscoveryDir(before) {
		t.Fatalf("directory metadata did not detect added file")
	}
}

func TestMatchesDiscoveryFileDefaultModTimeIgnoresContentOnlyChangeWithSameMetadata(t *testing.T) {
	restore := cachepolicy.SetForTest(cachepolicy.ModeMTime)
	defer restore()

	dir := t.TempDir()
	path := filepath.Join(dir, "go.mod")
	write := func(content string) {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("module example.com/one\n")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	meta, ok := statDiscoveryFile(path, false)
	if !ok {
		t.Fatalf("statDiscoveryFile(%q) failed", path)
	}

	write("module example.com/two\n")
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	if !matchesDiscoveryFile(meta, false) {
		t.Fatalf("default mod-time matching rejected unchanged size/modtime metadata")
	}
}

func TestMatchesDiscoveryFileContentModeDetectsContentOnlyChangeWithSameMetadata(t *testing.T) {
	restore := cachepolicy.SetForTest(cachepolicy.ModeContent)
	defer restore()

	dir := t.TempDir()
	path := filepath.Join(dir, "go.mod")
	write := func(content string) {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("module example.com/one\n")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	meta, ok := statDiscoveryFile(path, true)
	if !ok {
		t.Fatalf("statDiscoveryFile(%q) failed", path)
	}

	write("module example.com/two\n")
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	if matchesDiscoveryFile(meta, true) {
		t.Fatalf("content-based matching accepted changed file content")
	}
}

// TestRequestCachePath prevents tool upgrades and cross-target runs from
// sharing a result, including explicit overrides of a GOENV default.
func TestRequestCachePath(t *testing.T) {
	dir := t.TempDir()
	key := func(version, header string, env ...string) string {
		req := goListRequest{WD: dir, Env: append([]string{"WIRE_CACHE_DIR=" + dir}, env...), Patterns: []string{"."}}
		return requestCachePath(req, version, header)
	}
	base := key("v1.4.0", "")
	if base == "" || base != key("v1.4.0", "", "EDITOR=vim") {
		t.Fatal("unrelated environment settings changed the cache key")
	}
	for _, other := range []string{
		key("v1.4.1", ""), key("v1.4.0", "another header"),
		key("v1.4.0", "", "GOOS="+runtime.GOOS), key("v1.4.0", "", "GOARCH="+runtime.GOARCH),
		key("v1.4.0", "", "CGO_ENABLED=0"), key("v1.4.0", "", "GOWORK=off"),
		key("v1.4.0", "", "HOME=another"), key("v1.4.0", "", "XDG_CONFIG_HOME=config"),
		key("v1.4.0", "", "GOFLAGS=-tags=foo"), key("v1.4.0", "", "WIRE_LOADER_MODE=custom"),
	} {
		if other == "" || other == base {
			t.Errorf("request reused %q, expected a separate entry", other)
		}
	}
	if key("v1.4.0", "", "GOOS=linux", "GOOS=darwin") != key("v1.4.0", "", "GOOS=darwin") {
		t.Fatal("the last environment value must win")
	}
	for _, flag := range []string{"-overlay", "-modfile", "-pkgdir", "-toolexec"} {
		if key("v1.4.0", "", "GOFLAGS="+flag+"=external") != "" {
			t.Errorf("cached indirect input %s", flag)
		}
	}
}

// TestRequestConfig tracks workspace discovery above the module and local
// replacements whose module files are outside the working directory.
func TestRequestConfig(t *testing.T) {
	base := canonicalLoaderPath(t.TempDir())
	app := filepath.Join(base, "app")
	lib := filepath.Join(base, "lib")
	goenv := filepath.Join(base, "goenv")
	req := goListRequest{WD: app, Env: []string{"GOENV=" + goenv}}
	writeTestFile(t, filepath.Join(app, "go.mod"), "module app\n")
	writeTestFile(t, filepath.Join(lib, "go.mod"), "module lib\n")
	writeTestFile(t, goenv, "GOOS=linux\n")
	if err := os.MkdirAll(filepath.Join(lib, "child", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	snapshot := func() discoveryInputs {
		t.Helper()
		in := discoveryInputs{Dirs: []discoveryDirMeta{{Path: filepath.Join(lib, "child", "pkg")}}}
		if !in.captureConfig(req, map[string]bool{app: true, lib: true}) || in.validate() != unchanged {
			t.Fatal("stable build inputs failed validation")
		}
		return in
	}
	for _, change := range []struct{ name, content string }{
		{filepath.Join(base, "go.work"), "go 1.25\nuse ./app\n"},
		{filepath.Join(lib, "go.mod"), "module other\n"},
		{filepath.Join(lib, "child", "go.mod"), "module split\n"},
		{filepath.Join(app, "vendor", "modules.txt"), "# lib\n"},
		{goenv, "GOOS=windows\n"},
	} {
		in := snapshot()
		writeTestFile(t, change.name, change.content)
		if in.validate() != rediscover {
			t.Errorf("missed change to %s", change.name)
		}
	}
	for _, setting := range []string{"GOWORK=/other/go.work", "GOFLAGS=-overlay=elsewhere"} {
		writeTestFile(t, goenv, setting+"\n")
		var in discoveryInputs
		if in.captureConfig(req, nil) {
			t.Errorf("cached indirect configuration %s", setting)
		}
	}
}

// TestLocalSourcePackage covers both workspace modules and local replacements.
// Versioned dependencies use Go's immutable module cache.
func TestLocalSourcePackage(t *testing.T) {
	root := canonicalLoaderPath(t.TempDir())
	app, sibling := filepath.Join(root, "app"), filepath.Join(root, "sibling")
	for _, tc := range []struct {
		dir  string
		mod  *goListModule
		want bool
	}{
		{app, nil, true},
		{sibling, &goListModule{Main: true, Dir: sibling}, true},
		{sibling, &goListModule{Replace: &goListModule{Dir: sibling}}, true},
		{sibling, &goListModule{Replace: &goListModule{Dir: sibling, Version: "v1.0.0"}}, false},
		{sibling, &goListModule{Dir: sibling, Version: "v1.0.0"}, false},
		{sibling + "-other", &goListModule{Main: true, Dir: sibling}, false},
		{sibling, &goListModule{Main: true}, false},
	} {
		if got := isLocalSourcePackage(app, &packageMeta{Dir: tc.dir, Module: tc.mod}); got != tc.want {
			t.Errorf("local %s (%+v) = %t, want %t", tc.dir, tc.mod, got, tc.want)
		}
	}
}
