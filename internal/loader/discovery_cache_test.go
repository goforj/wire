package loader

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/tools/go/packages"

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
			c := CachedRequest[string]{path: "test", inputs: discoveryInputs{Files: []sourceInput{old, changed}}}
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
	for _, scenario := range []string{"module", "golist", "continuous"} {
		t.Run(scenario, func(t *testing.T) {
			req := moduleRequest(t, ".")
			req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir())
			if scenario == "golist" {
				req.Env = append(req.Env, "GOFLAGS=-trimpath")
			}
			selectFile := func(name string) {
				t.Helper()
				for _, file := range []string{"a.go", "b.go"} {
					tag := "!wireinject"
					if name == file {
						tag = "wireinject"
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

// TestDiscoveryDuringReplacement checks the module file before Go resolves a
// local dependency. A same-size edit must not bind the new path to old files.
func TestDiscoveryDuringReplacement(t *testing.T) {
	req := moduleRequest(t, ".")
	req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir())
	req.sourceOnly = true
	const mod = "module example.org/app\n\ngo 1.25.0\n\nrequire example.org/lib v0.0.0\nreplace example.org/lib => ./first\n"
	path := filepath.Join(req.WD, "go.mod")
	writeTestFile(t, path, mod)
	writeTestFile(t, filepath.Join(req.WD, "main.go"), "package app\nimport _ \"example.org/lib\"\n")
	for _, name := range []string{"first", "other"} {
		writeTestFile(t, filepath.Join(req.WD, name, "go.mod"), "module example.org/lib\n\ngo 1.25.0\n")
		writeTestFile(t, filepath.Join(req.WD, name, "lib.go"), "package lib\n")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	saved := false
	ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
		if !saved && label == "loader.discovery.golist.wall" {
			saved = true
			writeTestFile(t, path, strings.Replace(mod, "first", "other", 1))
			if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
		}
	})
	got, err := discover[string](ctx, req, "test", nil)
	if err != nil || !saved {
		t.Fatalf("discovery failed or missed the replacement: %v", err)
	}
	if m := got.snapshot.meta["example.org/lib"]; m == nil || filepath.Base(m.Dir) != "other" || got.path == "" {
		t.Fatalf("expected the second module, got %+v", m)
	}
}

// TestDiscoveryReplacementUndo changes the selected module only while Go
// resolves imports. Hashing go.mod before and after sees identical bytes.
func TestDiscoveryReplacementUndo(t *testing.T) {
	const version = "require example.org/lib v1.0.0\n"
	const manifest = "module example.org/app\ngo 1.25.0\n" + version
	const dirs = "replace example.org/lib => ./first\nreplace example.org/unused => ./other\n"
	for _, tc := range []struct{ name, file, original, from, to string }{
		{"version", "go.mod", manifest + "replace example.org/lib v1.0.0 => ./first\nreplace example.org/lib v1.0.1 => ./other\n", version, "require example.org/lib v1.0.1\n"},
		{"directory", "go.mod", manifest + dirs, "./first", "./other"},
		{"workspace", "go.work", "go 1.25.0\nuse .\n" + dirs, "./first", "./other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := moduleRequest(t, ".")
			req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir())
			req.sourceOnly = true
			mod := filepath.Join(req.WD, tc.file)
			if tc.file == "go.work" {
				req.Env = append(req.Env, "GOWORK="+mod)
				writeTestFile(t, filepath.Join(req.WD, "go.mod"), manifest)
			}
			writeTestFile(t, mod, tc.original)
			writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib\"\n")
			for _, dir := range []string{"first", "other"} {
				writeTestFile(t, filepath.Join(req.WD, dir, "go.mod"), "module example.org/lib\ngo 1.25.0\n")
				writeTestFile(t, filepath.Join(req.WD, dir, "lib.go"), "package lib\n")
			}
			edited, restored := false, false
			ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
				if !edited && (label == "loader.discovery.module.wall" || strings.HasPrefix(label, "loader.discovery.full=")) {
					writeTestFile(t, mod, strings.Replace(tc.original, tc.from, tc.to, 1))
					edited = true
				}
				if edited && !restored && label == "loader.discovery.golist.wall" {
					writeTestFile(t, mod, tc.original)
					restored = true
				}
			})
			for run := range 2 {
				meta, err := runGoList(ctx, req)
				if err != nil || !restored {
					t.Fatalf("did not complete the edit and undo: %v", err)
				}
				if m := meta["example.org/lib"]; m == nil || filepath.Base(m.Dir) != "first" {
					t.Errorf("run %d kept the temporary selection: %+v", run+1, m)
				}
			}
		})
	}
}

// TestWorkspaceRelativeReplacement protects cache hits when Go reports a
// module's relative replacement from the enclosing workspace directory.
func TestWorkspaceRelativeReplacement(t *testing.T) {
	req := moduleRequest(t, ".")
	work := filepath.Join(req.WD, "go.work")
	writeTestFile(t, work, "go 1.25.0\nuse ./app\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/go.mod"), "module example.org/lib\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/lib.go"), "package lib\n")
	req.WD = filepath.Join(req.WD, "app")
	req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir(), "GOWORK="+work)
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\nreplace example.org/lib => ../lib\n")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib\"\n")
	got, err := discover[string](t.Context(), req, "test", nil)
	if err != nil || got.path == "" {
		t.Fatalf("stable replacement was uncacheable: %v", err)
	}
	// A workspace-wide replacement also overrides a version-specific
	// directive in a member module.
	writeTestFile(t, work, "go 1.25.0\nuse ./app\nreplace example.org/lib => ./lib\n")
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\nreplace example.org/lib v1.0.0 => ../other\n")
	got, err = discover[string](t.Context(), req, "test", nil)
	if err != nil || got.path == "" {
		t.Fatalf("workspace override was uncacheable: %v", err)
	}
}

// TestSelectedModuleVersion rejects a transient upgrade even when neither
// version needs a local replacement directory.
func TestSelectedModuleVersion(t *testing.T) {
	req := moduleRequest(t, ".")
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\nreplace example.org/lib v1.0.1 => example.org/fork v1.2.0\n")
	var inputs discoveryInputs
	if !inputs.captureConfig(req, nil) {
		t.Fatal("could not capture module settings")
	}
	m := &goListModule{Path: "example.org/lib", Version: "v1.0.0"}
	meta := map[string]*packageMeta{m.Path: {Module: m}}
	if !inputs.matchesModules(meta) {
		t.Fatal("unrelated version-specific replacement affected selection")
	}
	m.Version = "v1.0.2"
	if inputs.matchesModules(meta) {
		t.Fatal("accepted the temporary version")
	}
	delete(inputs.required, m.Path)
	m.Version = "v1.0.1"
	m.Replace = &goListModule{Path: "example.org/fork", Version: "v1.2.0"}
	if !inputs.matchesModules(meta) {
		t.Fatal("rejected the matching versioned replacement")
	}
	m.Replace.Version = "v1.2.1"
	if inputs.matchesModules(meta) {
		t.Fatal("accepted the wrong replacement version")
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
	for _, mode := range []string{"diagnostic", "native", "retry"} {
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
	writeTestFile(t, filepath.Join(app, "go.mod"), "module app\nreplace a.example/mod => ../local\nreplace b.example/mod => b.example/mod v1.0.0\n")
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
		{filepath.Join(base, "local", "go.mod"), "module a.example/mod\nrequire x.example/lib v1.0.0\n"},
		{filepath.Join(base, "local", "go.mod"), "module a.example/mod\nrequire x.example/lib v1.1.0\n"},
		{filepath.Join(base, "go.work"), "go 1.25\nuse (\n./app\n./other\n)\nreplace c.example/mod => ./third\n"},
		{filepath.Join(base, "third", "go.mod"), "module c.example/mod\n"},
		{filepath.Join(base, "other", "go.mod"), "module other\nreplace d.example/mod => ../fourth\n"},
		{filepath.Join(base, "fourth", "go.mod"), "module d.example/mod\n"},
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
	writeTestFile(t, filepath.Join(base, "other", "go.mod"), "replace invalid\n")
	if new(discoveryInputs).captureConfig(req, nil) {
		t.Fatal("cached an invalid workspace member replacement")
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
	writeTestFile(t, filepath.Join(app, "go.mod"), "replace invalid\n")
	if new(discoveryInputs).captureConfig(req, nil) {
		t.Fatal("cached an invalid main module replacement")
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
