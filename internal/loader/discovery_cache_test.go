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
	if matchesDiscoveryDir(&before) {
		t.Fatalf("directory metadata did not detect added file")
	}
}

// TestRequestModuleReplacement requires a fresh selection when an editor
// preserves both size and modification time across a local replacement.
func TestRequestModuleReplacement(t *testing.T) {
	for _, mode := range []string{cachepolicy.ModeMTime, cachepolicy.ModeContent} {
		t.Run(mode, func(t *testing.T) {
			defer cachepolicy.SetForTest(mode)()
			dir := t.TempDir()
			path := filepath.Join(dir, "go.mod")
			const before = "module example.com/app\nreplace example.com/lib => ./libA\n"
			writeTestFile(t, path, before)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			req := goListRequest{WD: dir, Env: []string{"GOWORK=off", "GOENV=off"}}
			var in discoveryInputs
			if !in.captureConfig(req, map[string]bool{dir: true}) || in.validate() != unchanged {
				t.Fatal("could not reuse the original module")
			}
			writeTestFile(t, path, strings.Replace(before, "libA", "libB", 1))
			if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if in.validate() != rediscover {
				t.Fatal("reused the previous local replacement")
			}
		})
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
		{filepath.Join(base, "go.work"), "go 1.25\nuse (\n./app\n./other\n)\n"},
		{filepath.Join(base, "other", "go.mod"), "module other\n"},
		{filepath.Join(base, "vendor", "modules.txt"), "# replaced\n"},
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
	writeTestFile(t, filepath.Join(base, "go.work"), "bad directive\n")
	if new(discoveryInputs).captureConfig(req, nil) {
		t.Fatal("cached an unsupported workspace")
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

// TestExpectedOutputIsOnlyAddition distinguishes an initial write from other
// edits, including renames that leave the directory size unchanged.
func TestExpectedOutputIsOnlyAddition(t *testing.T) {
	dir := t.TempDir()
	src := "package example\n"
	writeTestFile(t, filepath.Join(dir, "a.go"), src)
	before, ok := statDiscoveryDir(dir, false)
	if !ok {
		t.Fatal("failed to read directory")
	}
	cache := CachedRequest[struct{}]{inputs: discoveryInputs{Dirs: []discoveryDirMeta{before}}}
	expected := filepath.Join(dir, "wire_gen.go")
	cache.ExpectOutput(expected, []byte(src))
	check := func(want bool) {
		t.Helper()
		if got := matchesDiscoveryDir(&cache.inputs.Dirs[0]); got != want {
			t.Fatalf("matchesDiscoveryDir = %t, want %t", got, want)
		}
	}
	check(true)
	other := filepath.Join(dir, "b.go")
	writeTestFile(t, other, src)
	check(false)
	writeTestFile(t, expected, src)
	check(false)
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.Rename(filepath.Join(dir, "a.go"), other); err != nil {
		t.Fatal(err)
	}
	check(false)
}

// TestExistingOutput tracks a clean, a diff and a rewrite of an injector that
// already existed on the first run. Unrelated source must still invalidate it.
func TestExistingOutput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wire_gen.go")
	const before = "//go:build !wireinject\n\npackage app\nconst X = 1\n"
	const after = "//go:build !wireinject\n\npackage app\nconst X = 2\n"
	writeTestFile(t, path, before)
	dm, ok := statDiscoveryDir(dir, false)
	if !ok {
		t.Fatal("failed to read directory")
	}
	f := sourceInput{Path: path, Role: ignored}
	if f.check() == rediscover {
		t.Fatal("failed to record existing output")
	}
	cache := CachedRequest[struct{}]{inputs: discoveryInputs{Dirs: []discoveryDirMeta{dm}, Files: []sourceInput{f}}}
	cache.ExpectOutput(path, []byte(after))
	d := &cache.inputs.Dirs[0]
	if len(cache.inputs.Files) != 0 || !matchesDiscoveryDir(d) {
		t.Fatal("diff invalidated the existing injector")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if !matchesDiscoveryDir(d) {
		t.Fatal("clean invalidated the injector")
	}
	writeTestFile(t, path, after)
	if !matchesDiscoveryDir(d) {
		t.Fatal("rewrite invalidated the injector")
	}
	writeTestFile(t, path, "package app\nconst X = 3\n")
	if matchesDiscoveryDir(d) {
		t.Fatal("included source mistaken for a generated file")
	}
}

// TestOutputPathCollision keeps input files in the selection when the requested
// output path is already part of the package or lacks a verified digest.
func TestOutputPathCollision(t *testing.T) {
	for _, role := range []sourceRole{dependency, ignored} {
		dir := t.TempDir()
		path := filepath.Join(dir, "existing.go")
		cache := CachedRequest[struct{}]{inputs: discoveryInputs{
			Dirs:  []discoveryDirMeta{{Path: dir, Entries: []string{"existing.go"}}},
			Files: []sourceInput{{Path: path, Role: role}},
		}}
		cache.ExpectOutput(path, []byte("package app\n"))
		if len(cache.inputs.Files) != 1 || cache.inputs.Dirs[0].Output != "" {
			t.Fatal("discarded application source")
		}
	}
}

// TestRequestCacheGoTool replaces Go at a stable PATH entry. The command's
// release tags can select different files even with identical source inputs.
func TestRequestCacheGoTool(t *testing.T) {
	dir := t.TempDir()
	name := "go"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	tool := filepath.Join(dir, name)
	t.Setenv("PATH", dir)
	key := func() string {
		return requestCachePath(goListRequest{WD: dir, Env: []string{"WIRE_CACHE_DIR=" + dir}}, "v1.5.0", nil)
	}
	if key() != "" {
		t.Fatal("cached a request without a Go command")
	}
	if err := os.WriteFile(tool, []byte("first"), 0755); err != nil {
		t.Fatal(err)
	}
	first := key()
	if first == "" || key() != first {
		t.Fatal("unchanged toolchain did not retain its key")
	}
	if err := os.WriteFile(tool, []byte("second"), 0755); err != nil {
		t.Fatal(err)
	}
	second := key()
	if second == "" || second == first {
		t.Fatal("in-place Go upgrade retained the old selection")
	}
	if err := os.Rename(tool, tool+".other"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tool+".other", tool); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if switched := key(); switched == "" || switched == second {
		t.Fatal("changing the toolchain symlink retained the old selection")
	}
}
