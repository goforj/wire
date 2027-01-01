package loader

import (
	"go/build"
	"go/version"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/tools/go/packages"
)

// readRequest tests cache validation without invoking the Go launcher.
func readRequest[T any](path string) *CachedRequest[T] {
	c, dec := openRequest[T](path)
	if c == nil || !c.restore(dec) {
		return nil
	}
	return c
}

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
	if f.source != nil {
		t.Fatal("an unchanged input retained its source bytes")
	}
	for _, tc := range []struct {
		from, to string
		want     cacheState
	}{
		{"linux", "darwin", rediscover},
		{"example", "renamed", rediscover},
		{"fmt", "strings", checkImports},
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

// TestPackageImports requires the complete selected package to agree with
// the original graph before a file can borrow an import from a sibling.
func TestPackageImports(t *testing.T) {
	const src = "package p\nimport _ \"fmt\"\n"
	for _, tc := range []struct {
		name string
		edit string
		want bool
	}{
		{"second use", src, true},
		{"aliased", "package p\nimport f \"fmt\"\n", true},
		{"last use removed", "package p\n", false},
		{"different import", "package p\nimport _ \"log\"\n", false},
		{"malformed", "package p\nimport (", false},
		{"native import", "package p\nimport \"C\"\n", false},
		{"remapped", src, false},
		{"cgo", src, false},
		{"untracked", src, false},
		{"late edit", src, false},
		{"removed", src, false},
		{"missing package", src, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, "p.go")
			peer := filepath.Join(dir, "other.go")
			writeTestFile(t, peer, src)
			old := sourceInput{Path: peer, Role: dependency}
			if old.check() != regenerate || old.check() != unchanged {
				t.Fatal("sibling was not fingerprinted")
			}
			m := &packageMeta{Dir: dir, GoFiles: []string{file, peer}, Imports: []string{"fmt"}}
			changed := sourceInput{Path: file, Role: dependency, source: []byte(tc.edit)}
			c := CachedRequest[string]{snapshot: &DiscoverySnapshot{}, path: "test", inputs: discoveryInputs{Files: []sourceInput{old, changed}}}
			c.snapshot.meta = map[string]*packageMeta{"example.org/p": m}
			switch tc.name {
			case "last use removed", "different import":
				m.GoFiles = []string{file}
			case "remapped":
				m.ImportMap = map[string]string{"fmt": "vendor/fmt"}
			case "cgo":
				m.CgoFiles = []string{"native.go"}
			case "untracked":
				c.inputs.Files = c.inputs.Files[1:]
			case "late edit":
				writeTestFile(t, peer, src+"// saved during validation\n")
			case "removed":
				if err := os.Remove(peer); err != nil {
					t.Fatal(err)
				}
			case "missing package":
				c.snapshot.meta = nil
			}
			if got := c.sameImports(); got != tc.want {
				t.Fatalf("same imports = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestDelayedSourceRead verifies that a warm miss can read a previously
// unchanged input without publishing an intervening edit under the old key.
func TestDelayedSourceRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dep.go")
	const original = "package dep\nconst Value = 1\n"
	const edited = "package dep\nconst Value = 2\n"
	writeTestFile(t, path, original)
	input := sourceInput{Path: path, Role: dependency}
	if input.check() != regenerate || input.check() != unchanged {
		t.Fatal("expected a previously fingerprinted dependency")
	}
	cache := CachedRequest[string]{
		path:   filepath.Join(dir, "cache.gob"),
		inputs: discoveryInputs{Files: []sourceInput{input}},
	}
	snapshot := cache.Discovery()
	read := func(want string) {
		t.Helper()
		data, err := snapshot.readSource(path)
		if err != nil || string(data) != want {
			t.Fatalf("read %q, %v, want %q", data, err, want)
		}
	}
	read(original)
	writeTestFile(t, path, edited)
	read(edited)
	writeTestFile(t, path, original)
	if err := cache.Store([]string{"edited"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cache.path); !os.IsNotExist(err) {
		t.Fatalf("published unverified source after undo: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.readSource(path); !os.IsNotExist(err) {
		t.Fatalf("lost source read error: %v", err)
	}
}

// TestDiscoverySavedTarget checks the same build constraints as the Go
// command when a developer uses go env -w or overrides a saved target.
func TestDiscoverySavedTarget(t *testing.T) {
	t.Setenv("GOOS", "")
	t.Setenv("GOARCH", "")
	t.Setenv("CGO_ENABLED", "")
	for _, scenario := range []string{"saved", "override", "cross"} {
		req := moduleRequest(t, ".")
		req.sourceOnly = true
		goenv := filepath.Join(req.WD, "goenv")
		settings := "GOOS=linux\nGOARCH=386\n"
		if scenario != "cross" || runtime.GOOS == "linux" && runtime.GOARCH == "386" {
			settings += "CGO_ENABLED=0\n"
		}
		writeTestFile(t, goenv, settings)
		req.Env = append(req.Env, "GOENV="+goenv, "WIRE_CACHE_DIR="+t.TempDir())
		want := "linux.go"
		if scenario == "override" {
			req.Env = append(req.Env, "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=1")
			want = "windows.go"
		}
		writeTestFile(t, filepath.Join(req.WD, "linux.go"), "//go:build linux && 386 && !cgo\n\npackage app\n")
		writeTestFile(t, filepath.Join(req.WD, "windows.go"), "//go:build windows && amd64 && cgo\n\npackage app\n")
		passes := 0
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			if label == "loader.discovery.cache_build.wall" {
				passes++
			}
		})
		got, err := discover[string](ctx, req, "test", nil)
		if err != nil || got.path == "" || passes != 1 {
			t.Fatalf("%s: expected one cacheable selection for %s, got %d passes, %v", scenario, want, passes, err)
		}
		files := got.snapshot.meta["example.org/app"].GoFiles
		if len(files) != 1 || filepath.Base(files[0]) != want {
			t.Fatalf("want %s, got %v", want, files)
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

// TestPackageSelectionEnv keeps caller settings intact even when a library
// client supplies a shared environment with spare capacity or repeated keys.
func TestPackageSelectionEnv(t *testing.T) {
	t.Setenv("GODEBUG", "gctrace=0")
	if got := envValue(packageSelectionEnv(nil), "GODEBUG"); got != "gctrace=0,goindex=0" {
		t.Fatalf("inherited GODEBUG = %q", got)
	}
	if got := packageSelectionEnv([]string{}); !slices.Equal(got, []string{"GODEBUG=goindex=0"}) {
		t.Fatalf("empty environment became %q", got)
	}
	shared := []string{"GODEBUG=gctrace=1", "GOOS=linux", "GODEBUG=goindex=1,gctrace=0", "unrelated"}
	before := slices.Clone(shared)
	got := packageSelectionEnv(shared[:3])
	want := []string{"GOOS=linux", "GODEBUG=goindex=1,gctrace=0,goindex=0"}
	if !slices.Equal(got, want) || !slices.Equal(shared, before) || os.Getenv("GODEBUG") != "gctrace=0" {
		t.Fatalf("child = %q, caller = %q, process = %q", got, shared, os.Getenv("GODEBUG"))
	}
}

// TestReleaseTagMismatch prevents caching a stale listing when the active
// toolchain disagrees with it or cannot confirm the release tags.
func TestReleaseTagMismatch(t *testing.T) {
	req := moduleRequest(t, ".")
	path := filepath.Join(req.WD, "future.go")
	const src = "//go:build go1.99\n\npackage app\n"
	writeTestFile(t, path, src)
	env, err := queryGoEnv(t.Context(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	req.active = env
	changed := func(role sourceRole, bc *build.Context) bool {
		in := discoveryInputs{Files: []sourceInput{{Path: path, Role: role, checkBuild: true}}}
		return in.selectionChanged(t.Context(), req, bc, time.Now().Add(time.Hour), nil)
	}
	if !changed(target, nil) {
		t.Fatal("accepted a file requiring a future release")
	}
	if changed(ignored, nil) {
		t.Fatal("discarded an unchanged selection")
	}
	for _, change := range []func(*goEnvironment){
		func(e *goEnvironment) { e.GOROOT = t.TempDir() },
		func(e *goEnvironment) { e.GOARCH = "other" },
		func(e *goEnvironment) { e.GOVERSION = "go1.99.0" },
		func(e *goEnvironment) {
			e.CGO_ENABLED = "0"
			if env.CGO_ENABLED == "0" {
				e.CGO_ENABLED = "1"
			}
		},
	} {
		req.active = env
		change(&req.active)
		if !changed(ignored, nil) {
			t.Error("accepted build tags from a different Go environment")
		}
	}
	req.active = env
	req.WD = filepath.Join(req.WD, "missing")
	if !changed(ignored, nil) {
		t.Fatal("accepted the listing without confirming release tags")
	}
	if changed(ignored, &build.Default) {
		t.Fatal("an in-process selection should reuse its original build context")
	}
}

// TestRestoredBuildTags primes Go's directory index, then swaps the active
// provider without changing either file's size or modification time.
func TestRestoredBuildTags(t *testing.T) {
	for _, scenario := range []string{"cached", "fresh", "driver", "wildcard", "workspace", "replacement", "legacy"} {
		t.Run(scenario, func(t *testing.T) {
			req := moduleRequest(t, "./providers")
			req.sourceOnly = true
			req.Env = append(req.Env, "GOFLAGS=-trimpath", "GODEBUG=goindex=1", "WIRE_CACHE_DIR="+t.TempDir())
			path := "example.org/app/providers"
			switch scenario {
			case "wildcard":
				req.Patterns = []string{"./..."}
				writeTestFile(t, filepath.Join(req.WD, "root.go"), "package app\n")
			case "workspace":
				work := filepath.Join(req.WD, "go.work")
				writeTestFile(t, work, "go 1.25.0\n\nuse .\n")
				req.Env = append(req.Env, "GOFLAGS=", "GOWORK="+work)
			case "replacement":
				req.Patterns = []string{"."}
				req.Env = append(req.Env, "GOFLAGS=")
				path = "example.org/lib/providers"
				writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\n\ngo 1.25.0\nrequire example.org/lib v0.0.0\nreplace example.org/lib => ./lib\n")
				writeTestFile(t, filepath.Join(req.WD, "root.go"), "package app\nimport _ \"example.org/lib/providers\"\n")
				writeTestFile(t, filepath.Join(req.WD, "lib/go.mod"), "module example.org/lib\n\ngo 1.25.0\n")
			}
			dir := filepath.Join(req.WD, "providers")
			if scenario == "replacement" {
				dir = filepath.Join(req.WD, "lib/providers")
			}
			write := func(name, tag string) {
				t.Helper()
				file := filepath.Join(dir, name)
				directive := "//go:build "
				if scenario == "legacy" {
					directive = "// +build "
				}
				writeTestFile(t, file, directive+tag+"wireinject\n\npackage providers\n")
				stamp := time.Unix(1000000000, 0)
				if err := os.Chtimes(file, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			if scenario != "wildcard" {
				write("first.go", " ")
			}
			write("next.go", "!")
			prime := exec.CommandContext(t.Context(), "go", "list", "-e", "-tags=wireinject", path)
			prime.Dir, prime.Env = req.WD, req.Env
			if out, err := prime.CombinedOutput(); err != nil {
				t.Fatalf("prime file selection: %v\n%s", err, out)
			}
			if scenario == "cached" || scenario == "workspace" {
				meta, err := runGoList(t.Context(), req)
				if err != nil || meta[path] == nil || len(meta[path].GoFiles) != 1 || filepath.Base(meta[path].GoFiles[0]) != "first.go" {
					t.Fatalf("initial file selection: %v, %v", meta, err)
				}
			}
			if scenario != "wildcard" {
				write("first.go", "!")
			}
			write("next.go", " ")
			var files []string
			if scenario == "driver" {
				result, err := LoadPackages(t.Context(), PackageLoadRequest{
					WD: req.WD, Env: req.Env, Patterns: req.Patterns,
					LoaderMode: ModeFallback, Mode: packages.NeedName | packages.NeedFiles,
				})
				if err != nil || len(result.Packages) != 1 {
					t.Fatalf("load providers: %v, %v", result, err)
				}
				files = result.Packages[0].GoFiles
			} else {
				req.Fresh = scenario == "fresh"
				meta, err := runGoList(t.Context(), req)
				if err != nil || meta[path] == nil {
					t.Fatalf("discover providers: %v, %v", meta, err)
				}
				files = meta[path].GoFiles
			}
			if len(files) != 1 || filepath.Base(files[0]) != "next.go" {
				t.Fatalf("stale provider selection after tag swap: %v", files)
			}
		})
	}
}

// TestRestoredReplacementImports changes a transitive import without changing
// the package name, selected filenames, file size or modification time.
func TestRestoredReplacementImports(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly, req.Fresh = true, true
	req.Env = append(req.Env, "GODEBUG=goindex=1")
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\n\ngo 1.25.0\nrequire example.org/lib v0.0.0\nreplace example.org/lib => ./lib\n")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib\"\n")
	lib := filepath.Join(req.WD, "lib")
	writeTestFile(t, filepath.Join(lib, "go.mod"), "module example.org/lib\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(lib, "lib.go"), "package lib\nimport _ \"example.org/lib/sub\"\n")
	for _, name := range []string{"red", "blu"} {
		writeTestFile(t, filepath.Join(lib, name, "value.go"), "package value\n")
	}
	file := filepath.Join(lib, "sub/sub.go")
	for _, name := range []string{"red", "blu"} {
		want := "example.org/lib/" + name
		writeTestFile(t, file, "package sub\nimport _ \""+want+"\"\n")
		stamp := time.Unix(1000000000, 0)
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		meta, err := runGoList(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		sub := meta["example.org/lib/sub"]
		if sub == nil || !slices.Equal(sub.Imports, []string{want}) || meta[want] == nil {
			t.Fatalf("missing transitive import %s in %+v", want, sub)
		}
	}
}

// TestDiscoveryDuringSave forces an edit between selection and fingerprinting.
// Once writes settle, the cached file set must match a fresh selection.
func TestDiscoveryDuringSave(t *testing.T) {
	for _, scenario := range []string{"module", "golist", "release", "continuous"} {
		t.Run(scenario, func(t *testing.T) {
			req := moduleRequest(t, ".")
			req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir())
			if scenario == "golist" {
				req.Env = append(req.Env, "GOFLAGS=-trimpath")
			}
			activeTag := "wireinject"
			if scenario == "release" {
				// An older Wire binary could mistake the edited headers
				// for a valid selection using its own Go release tags.
				req.sourceOnly = true
				out, err := goCommand(t.Context(), req, "env", "GOVERSION").Output()
				if err != nil {
					t.Fatal(err)
				}
				activeTag = version.Lang(strings.TrimSpace(string(out)))
			}
			selectFile := func(name string) {
				t.Helper()
				for _, file := range []string{"a.go", "b.go"} {
					tag := activeTag
					if name != file {
						tag = "!" + tag
					}
					path := filepath.Join(req.WD, file)
					writeTestFile(t, path, "//go:build "+tag+"\n\npackage app\n")
					stamp := time.Unix(1000000000, 0)
					if err := os.Chtimes(path, stamp, stamp); err != nil {
						t.Fatal(err)
					}
				}
			}
			selectFile("a.go")
			listings := 0
			ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
				if elapsed == 0 || label != "loader.discovery.module.wall" && label != "loader.discovery.golist.wall" {
					return
				}
				listings++
				if listings == 1 {
					selectFile("b.go")
				} else if scenario == "continuous" {
					selectFile("a.go")
				}
			})
			got, err := discover[string](ctx, req, "test", nil)
			if err != nil || listings != 2 {
				t.Fatalf("want one retry, got %d listings and %v", listings, err)
			}
			if scenario == "continuous" {
				if got.path != "" {
					t.Fatal("cached a selection while inputs were still changing")
				}
				return
			}
			files := got.snapshot.meta["example.org/app"].GoFiles
			if len(files) != 1 || filepath.Base(files[0]) != "b.go" || got.path == "" {
				t.Fatalf("want a cacheable selection of b.go, got %v, %q", files, got.path)
			}
		})
	}
}

// TestDiscoveryWithoutCgo checks both an initially excluded file and its
// activation by removing the import of C without changing the build tags.
func TestDiscoveryWithoutCgo(t *testing.T) {
	req := moduleRequest(t, ".")
	req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir(), "CGO_ENABLED=0")
	writeTestFile(t, filepath.Join(req.WD, "pure.go"), "package app\n")
	native := filepath.Join(req.WD, "native.go")
	writeTestFile(t, native, "package app\nimport \"C\"\nvar Native int\n")
	listings := 0
	ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
		if elapsed != 0 && (label == "loader.discovery.module.wall" || label == "loader.discovery.golist.wall") {
			listings++
		}
	})
	cache, err := discover[string](ctx, req, "test", nil)
	if err != nil || listings != 1 {
		t.Fatalf("want one selection, got %d and %v", listings, err)
	}
	if err := cache.Store([]string{"pure"}); err != nil || readRequest[string](cache.path) == nil {
		t.Fatalf("did not cache the pure Go selection: %v", err)
	}
	writeTestFile(t, native, "package app\nvar Native int\n")
	if readRequest[string](cache.path) != nil {
		t.Fatal("reused the selection after native.go became a pure Go file")
	}
}

// TestReselectedGeneration keeps a second loader's result out of the first
// selection's cache, even if both loads succeed.
func TestReselectedGeneration(t *testing.T) {
	for _, mode := range []string{"custom", "native", "retry"} {
		t.Run(mode, func(t *testing.T) {
			r := moduleRequest(t, ".")
			writeTestFile(t, filepath.Join(r.WD, "main.go"), "package app\nimport \"cmp\"\nvar Value = cmp.Or(1, 2)\n")
			req := PackageLoadRequest{
				WD: r.WD, Env: append(r.Env, "WIRE_CACHE_DIR="+t.TempDir()),
				Patterns: r.Patterns, Mode: packages.LoadAllSyntax,
			}
			cache, err := DiscoverGeneration[string](t.Context(), req, "test", nil)
			if err != nil || cache.path == "" {
				t.Fatalf("want a cacheable request, got %v", err)
			}
			req.Discovery = cache.Discovery()
			if mode == "custom" {
				req.LoaderMode = ModeCustom
			}
			if mode == "native" {
				req.LoaderMode = ModeFallback
			}
			if mode == "retry" {
				_, err = reloadSource(t.Context(), req)
			} else {
				_, err = LoadPackages(t.Context(), req)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := cache.Store([]string{"different selection"}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(cache.path); !os.IsNotExist(err) {
				t.Fatalf("unexpected cache after reselection: %v", err)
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
		path, _ := requestCachePath(req, version, header)
		return path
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

// TestLocalSourcePackage distinguishes editable sources, including vendored
// versions, from packages in Go's immutable module cache.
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
		{filepath.Join(root, "vendor/example.org/lib"), &goListModule{Version: "v1.0.0"}, true},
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

// TestGoToolLayout checks the boundary between a direct SDK and the query
// needed for a loose copy of Go or a nonstandard executable location.
func TestGoToolLayout(t *testing.T) {
	sdk := t.TempDir()
	tool := filepath.Join(sdk, "bin", "go")
	if goToolRoots(tool, tool) != nil {
		t.Fatal("trusted a bin directory outside an SDK")
	}
	writeTestFile(t, filepath.Join(sdk, "pkg", "tool", "compile"), "tool")
	if !slices.Equal(goToolRoots(tool, tool), []string{sdk}) || goToolRoots(filepath.Join(sdk, "tools", "go"), tool) != nil {
		t.Fatal("expected only the standard bin directory to identify the SDK")
	}
}

// useGoLauncher isolates the launcher and its state outside the module.
// Changing a build setting must not invalidate the package directory.
func useGoLauncher(t *testing.T, req *goListRequest, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	tool, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	req.Env = append(req.Env, "PATH="+os.Getenv("PATH"), "REAL_GO="+tool, "STATE="+bin, "WIRE_CACHE_DIR="+t.TempDir())
	return bin
}

// TestGoLauncher switches SDKs behind one executable without changing PATH.
// Alternate roots for the same SDK keep the test independent of downloads.
func TestGoLauncher(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\n")
	root, err := goCommand(t.Context(), req, "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	sdk := strings.TrimSpace(string(root))
	other := filepath.Join(t.TempDir(), "other")
	if err := os.Symlink(sdk, other); err != nil {
		t.Skip(err)
	}
	useGoLauncher(t, &req, `#!/bin/sh
IFS= read -r GOROOT < .sdk || exit 1
export GOROOT
if [ -f .flags ]; then
	IFS= read -r GOFLAGS < .flags || exit 1
	export GOFLAGS
fi
if [ -f .reply ] && [ "$3" = GOVERSION ]; then
	cat .reply
	exit 0
fi
if [ -f .switch ]; then
	mv .switch .sdk
fi
exec "$GOROOT/bin/go" "$@"
`)
	req.Env = append(req.Env, "GOTOOLCHAIN=local")
	selectSDK := func(dir string, wantHit bool) {
		t.Helper()
		writeTestFile(t, filepath.Join(req.WD, ".sdk"), dir+"\n")
		cache, err := discover[string](t.Context(), req, "test", nil)
		if err != nil {
			t.Fatal(err)
		}
		if cache.reused != wantHit {
			t.Fatalf("SDK %s: hit=%t, want %t", dir, cache.reused, wantHit)
		}
		if err := cache.Store([]string{"ok"}); err != nil {
			t.Fatal(err)
		}
	}
	selectSDK(sdk, false)
	selectSDK(sdk, true)
	selectSDK(other, false)
	selectSDK(other, true)
	// The same SDK can select different files through launcher flags.
	flags := filepath.Join(req.WD, ".flags")
	writeTestFile(t, flags, "-trimpath\n")
	selectSDK(other, false)
	selectSDK(other, true)
	writeTestFile(t, flags, "-overlay=files.json\n")
	if _, err := discover[string](t.Context(), req, "test", nil); err == nil || !strings.Contains(err.Error(), "remove -overlay") {
		t.Fatalf("launcher overlay should prevent reuse: %v", err)
	}
	writeTestFile(t, flags, "-trimpath\n")
	selectSDK(other, true)
	writeTestFile(t, filepath.Join(req.WD, "alternate.mod"), "module example.org/app\n\ngo 1.25.0\n")
	writeTestFile(t, flags, "-modfile=alternate.mod\n")
	selectSDK(other, false)
	selectSDK(other, false)
	if err := os.Remove(flags); err != nil {
		t.Fatal(err)
	}
	selectSDK(other, false)
	selectSDK(other, true)
	reply := filepath.Join(req.WD, ".reply")
	for _, body := range []string{"invalid", `{"GOVERSION":"go1.25"}`, `{"GOROOT":"/sdk"}`, `{"GOVERSION":"go1.25","GOROOT":"/sdk"}`} {
		writeTestFile(t, reply, body)
		selectSDK(other, false)
		selectSDK(other, false)
	}
	if err := os.Remove(reply); err != nil {
		t.Fatal(err)
	}
	// A malformed reply on the final check must not publish the selection.
	req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir())
	ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
		if label == "loader.discovery.cache_build.wall" {
			writeTestFile(t, reply, "invalid")
		}
	})
	cache, err := discover[string](ctx, req, "test", nil)
	if err != nil || cache.path != "" {
		t.Fatalf("expected uncached results after a failed verification: %v, %v", cache, err)
	}
	if err := os.Remove(reply); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(req.WD, ".sdk")); err != nil {
		t.Fatal(err)
	}
	if _, err := discover[string](t.Context(), req, "test", nil); err == nil {
		t.Fatal("a failed launcher query reused cached files")
	}
	// Switch again during a fresh selection. Reverting the switch must
	// not recover an entry made while the project used the other SDK.
	req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir())
	writeTestFile(t, filepath.Join(req.WD, ".switch"), other+"\n")
	selectSDK(sdk, false)
	selectSDK(sdk, false)
	selectSDK(sdk, true)
}

// TestTemporarySelection covers untagged packages. A launcher may change
// the SDK or target only for go list, between identical go env responses.
func TestTemporarySelection(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"syscall\"\n")
	env, err := queryGoEnv(t.Context(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	bin := useGoLauncher(t, &req, `#!/bin/sh
set -e
export GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOFLAGS=-trimpath
if [ "$1" = list ] && [ "$3" = -e ] && [ -f "$STATE/switch" ]; then
	rm "$STATE/switch"
	case "$SWITCH" in
		sdk) export GOROOT="$STATE/other" ;;
		target) export GOOS=darwin ;;
	esac
fi
exec "$GOROOT/bin/go" "$@"
`)
	if err := os.Symlink(env.GOROOT, filepath.Join(bin, "other")); err != nil {
		t.Skip(err)
	}
	req.Env = append(req.Env, "GOTOOLCHAIN=local", "GOROOT="+env.GOROOT)
	fresh, err := goList(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	want := fresh["syscall"]
	for _, change := range []string{"sdk", "target"} {
		t.Run(change, func(t *testing.T) {
			r := req
			r.Env = append(req.Env, "SWITCH="+change, "WIRE_CACHE_DIR="+t.TempDir())
			writeTestFile(t, filepath.Join(bin, "switch"), "")
			for _, hit := range []bool{false, true} {
				c, err := discover[string](t.Context(), r, "test", nil)
				if err != nil {
					t.Fatal(err)
				}
				got := c.snapshot.meta["syscall"]
				if c.reused != hit || got == nil || got.ImportDir != want.ImportDir || !slices.Equal(got.GoFiles, want.GoFiles) {
					t.Fatalf("expected original syscall files with hit=%t, got hit=%t", hit, c.reused)
				}
				if err := c.Store(nil); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// TestImportsDuringGoQuery keeps an editor that preserves timestamps from
// pairing new source bytes with the imports of the old provider.
func TestImportsDuringGoQuery(t *testing.T) {
	for _, phase := range []string{"fresh", "warm"} {
		t.Run(phase, func(t *testing.T) {
			req := moduleRequest(t, ".")
			req.sourceOnly = true
			dir := useGoLauncher(t, &req, `#!/bin/sh
set -e
if [ -f "$STATE/pending" ]; then
	if [ "$PHASE $1" = "warm env" ] || [ "$PHASE $1 $2" = "fresh list -f" ]; then
		cat "$STATE/pending" > app.go
		touch -r "$STATE/pending" app.go
		rm "$STATE/pending"
	fi
fi
exec "$REAL_GO" "$@"
`)
			req.Env = append(req.Env, "PHASE="+phase, "GOFLAGS=-trimpath")
			for _, name := range []string{"old", "new"} {
				writeTestFile(t, filepath.Join(req.WD, name, "lib.go"), "package lib\n")
			}
			save := func(path, name string) {
				t.Helper()
				writeTestFile(t, path, "//go:build wireinject\n\npackage app\nimport _ \"example.org/app/"+name+"\"\n")
				stamp := time.Unix(1000000000, 0)
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			save(filepath.Join(req.WD, "app.go"), "old")
			if phase == "warm" {
				if meta, err := runGoList(t.Context(), req); err != nil || meta["example.org/app/old"] == nil {
					t.Fatalf("initial selection: %v, %v", meta, err)
				}
			}
			save(filepath.Join(dir, "pending"), "new")
			for range 2 {
				meta, err := runGoList(t.Context(), req)
				if err != nil || meta["example.org/app/new"] == nil || meta["example.org/app/old"] != nil {
					t.Fatalf("expected only the new import: %v, %v", meta, err)
				}
			}
		})
	}
}

// TestWorkspaceLinkDuringTagCheck changes the provider directory without
// touching either go.mod, the workspace or the original source files.
func TestWorkspaceLinkDuringTagCheck(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "//go:build wireinject\n\npackage app\nimport _ \"example.org/lib\"\n")
	dir := useGoLauncher(t, &req, `#!/bin/sh
set -e
if [ "$1" = list ] && [ "$2" = -f ] && [ -L "$STATE/next" ]; then
	rm "$STATE/lib"
	mv "$STATE/next" "$STATE/lib"
fi
exec "$REAL_GO" "$@"
`)
	work := filepath.Join(dir, "go.work")
	writeTestFile(t, work, "go 1.25.0\nuse (\n"+req.WD+"\n./lib\n)\n")
	req.Env = append(req.Env, "GOWORK="+work, "GOPROXY=off", "GOFLAGS=-trimpath")
	for _, name := range []string{"lib", "next"} {
		root := filepath.Join(dir, name+"-src")
		writeTestFile(t, filepath.Join(root, "go.mod"), "module example.org/lib\ngo 1.25.0\n")
		writeTestFile(t, filepath.Join(root, name+".go"), "package lib\n")
		if err := os.Symlink(root, filepath.Join(dir, name)); err != nil {
			t.Skip(err)
		}
	}
	meta, err := runGoList(t.Context(), req)
	if got := meta["example.org/lib"]; err != nil || got == nil || got.Dir != canonicalLoaderPath(filepath.Join(dir, "next-src")) {
		t.Fatalf("expected the new provider directory on the first run, got %+v, %v", got, err)
	}
}

// TestEditDuringTagCheck simulates a save during the last go list.
// The initial result should include both module and source file changes.
func TestEditDuringTagCheck(t *testing.T) {
	for _, edit := range []struct {
		file, contents, module string
		files                  int
	}{
		{"go.mod", "module example.org/renamed\n\ngo 1.25.0\n", "example.org/renamed", 1},
		{"new.go", "package app\n", "example.org/app", 2},
	} {
		t.Run(edit.file, func(t *testing.T) {
			req := moduleRequest(t, ".")
			req.sourceOnly = true
			writeTestFile(t, filepath.Join(req.WD, "app.go"), "//go:build wireinject\n\npackage app\n")
			bin := useGoLauncher(t, &req, `#!/bin/sh
set -e
if [ "$1" = list ] && [ "$2" = -f ] && [ -f "$STATE/new" ]; then
	mv "$STATE/new" "$EDIT"
fi
exec "$REAL_GO" "$@"
`)
			req.Env = append(req.Env, "GOFLAGS=-trimpath", "EDIT="+edit.file)
			writeTestFile(t, filepath.Join(bin, "new"), edit.contents)
			c, err := discover[string](t.Context(), req, "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			if pkg := c.snapshot.meta[edit.module]; pkg == nil || len(pkg.GoFiles) != edit.files {
				t.Fatalf("expected %s with %d files after the save, got %+v", edit.module, edit.files, pkg)
			}
		})
	}
}

// TestTemporaryBuildFlags simulates a launcher switching CPU features for
// both package selection and tag verification, then restoring the original
// value. A stale provider would otherwise survive the switch.
func TestTemporaryBuildFlags(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	old := filepath.Join(req.WD, "old.go")
	writeTestFile(t, old, "//go:build !amd64.v2\n\npackage app\n")
	writeTestFile(t, filepath.Join(req.WD, "new.go"), "//go:build amd64.v2\n\npackage app\n")
	bin := useGoLauncher(t, &req, `#!/bin/sh
set -e
export GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOFLAGS=-trimpath GOAMD64=v1
if [ -f "$STATE/active" ]; then
	export GOAMD64=v2
	if [ "$2" = -f ]; then rm "$STATE/active"; fi
elif [ "$3" = GOVERSION ] && [ -f "$STATE/start" ]; then
	mv "$STATE/start" "$STATE/active"
fi
exec "$REAL_GO" "$@"
`)
	writeTestFile(t, filepath.Join(bin, "start"), "")
	for _, hit := range []bool{false, true} {
		c, err := discover[string](t.Context(), req, "test", nil)
		if err != nil {
			t.Fatal(err)
		}
		app := c.snapshot.meta["example.org/app"]
		if c.reused != hit || app == nil || !slices.Equal(app.GoFiles, []string{old}) {
			t.Fatalf("expected original provider with hit=%t, got hit=%t, package %+v", hit, c.reused, app)
		}
		if err := c.Store(nil); err != nil {
			t.Fatal(err)
		}
	}
}

// TestModuleEnvironmentSnapshot makes the Go command unavailable after
// resolving the target. A second lookup could see a different toolchain.
func TestModuleEnvironmentSnapshot(t *testing.T) {
	req := moduleRequest(t, ".")
	var err error
	req.active, err = queryGoEnv(t.Context(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	if req.active.GOVERSION != runtime.Version() {
		t.Skip("the project uses a different Go version")
	}
	t.Setenv("PATH", t.TempDir())
	graph, err := newModuleGraph(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if graph.build.GOROOT != canonicalLoaderPath(req.active.GOROOT) || graph.build.GOARCH != req.active.GOARCH {
		t.Fatal("the module scan changed the selected SDK")
	}
}

// TestSDKLayoutDuringDiscovery adds an SDK marker after the first lookup.
// Even with the same effective target, the old key cannot own this result.
func TestSDKLayoutDuringDiscovery(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\n")
	tool, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	sdk, err := queryGoEnv(t.Context(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	root := canonicalLoaderPath(t.TempDir())
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tool, filepath.Join(bin, filepath.Base(tool))); err != nil {
		t.Skip(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	req.Env = append(req.Env, "PATH="+os.Getenv("PATH"), "GOROOT="+sdk.GOROOT, "WIRE_CACHE_DIR="+t.TempDir())
	ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
		if label == "loader.discovery.cache_read.wall" {
			writeTestFile(t, filepath.Join(root, "pkg", "tool", "compile"), "tool")
		}
	})
	c, err := discover[string](ctx, req, "test", nil)
	if err != nil || c.path != "" {
		t.Fatalf("cached a changing SDK layout: %v, %v", c, err)
	}
	stable, err := discover[string](t.Context(), req, "test", nil)
	if err != nil || stable.path == "" {
		t.Fatalf("failed to cache the stable layout: %v, %v", stable, err)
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
		path, _ := requestCachePath(goListRequest{WD: dir, Env: []string{"WIRE_CACHE_DIR=" + dir}}, "v1.5.0", nil)
		return path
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

// TestLateInjectorError models a repair finishing while the first failing
// request is still checking its imports. The successful output must win.
func TestLateInjectorError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "request.gob")
	failed := CachedRequest[string]{path: path, snapshot: &DiscoverySnapshot{sourceOnly: true}}
	repaired := CachedRequest[string]{path: path, snapshot: &DiscoverySnapshot{}}
	if err := repaired.Store([]string{"fixed"}); err != nil {
		t.Fatal(err)
	}
	if err := failed.Store(nil); err != nil {
		t.Fatal(err)
	}
	if c := readRequest[string](path); c == nil || !slices.Equal(c.Results, []string{"fixed"}) {
		t.Fatal("a late error replaced the repaired injector")
	}
}

// TestSDKLayoutChange toggles only the directories that make Go recognize
// an SDK. The executable and its link stay unchanged.
func TestSDKLayoutChange(t *testing.T) {
	req := moduleRequest(t, ".")
	req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir())
	real, alias := canonicalLoaderPath(t.TempDir()), canonicalLoaderPath(t.TempDir())
	name := "go"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	tool := filepath.Join(real, "bin", name)
	writeTestFile(t, tool, "go")
	if err := os.Chmod(tool, 0755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(real, "pkg", "tool", "compile"), "tool")
	bin := filepath.Join(alias, "tools", "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tool, filepath.Join(bin, name)); err != nil {
		t.Skip(err)
	}
	t.Setenv("PATH", bin)
	key := func(want ...string) string {
		t.Helper()
		path, tool := requestCachePath(req, "test", nil)
		if !slices.Equal(tool.roots, want) {
			t.Errorf("SDK roots = %v, want %v", tool.roots, want)
		}
		if path == "" {
			t.Fatal("missing cache key")
		}
		return path
	}
	plain := key(real)
	for _, tc := range []struct {
		root string
		want []string
	}{
		{filepath.Dir(bin), []string{filepath.Dir(bin), real}},
		{alias, nil},
	} {
		root := tc.root
		marker := filepath.Join(root, "pkg")
		if err := os.Symlink(filepath.Join(real, "pkg"), marker); err != nil {
			t.Fatal(err)
		}
		if key(tc.want...) == plain {
			t.Errorf("missed the SDK at %s", root)
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		if key(real) != plain {
			t.Fatalf("failed to restore the original key after removing %s", marker)
		}
	}
}

// TestIncompleteRequest never publishes failed generation or a local type
// bundle from an incomplete dependency, even when an earlier check succeeded.
func TestIncompleteRequest(t *testing.T) {
	file := filepath.Join(t.TempDir(), "request.gob")
	c := &CachedRequest[string]{path: file, snapshot: &DiscoverySnapshot{
		sourceOnly: true,
		meta:       map[string]*packageMeta{"app": {ImportPath: "app"}},
		localTypes: declarationBundle{Paths: []string{"dep"}, Data: []byte("partial")},
	}}
	c.snapshot.incomplete.Store(true)
	if err := c.Store(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("wrote a failed incomplete request: %v", err)
	}
	if err := c.Store([]string{"ok"}); err != nil {
		t.Fatal(err)
	}
	hit := readRequest[string](file)
	if hit == nil || !slices.Equal(hit.Results, []string{"ok"}) || !hit.inputs.RecheckBodies {
		t.Fatal("missing output from successful targeted generation")
	}
	_, dec := openRequest[string](file)
	var results []string
	var meta map[string]*packageMeta
	var saved declarationBundle
	if dec.Decode(&results) != nil || dec.Decode(&meta) != nil || dec.Decode(&saved) != nil || meta["app"] == nil || len(saved.Paths)+len(saved.Data) != 0 {
		t.Fatal("incomplete request published local types or lost the file selection")
	}
}

// TestEmptyCachedRequest preserves the zero value for callers without a cache path.
func TestEmptyCachedRequest(t *testing.T) {
	var c CachedRequest[string]
	if err := c.Store(nil); err != nil {
		t.Fatal(err)
	}
	if d := c.Discovery(); d.cacheTypes || c.Discovery() != d {
		t.Fatal("uncached discovery should keep one empty snapshot")
	}
}
