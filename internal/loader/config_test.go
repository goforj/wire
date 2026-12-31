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

package loader

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goforj/wire/internal/cachepolicy"
)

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
	in := snapshot()
	writeTestFile(t, filepath.Join(base, "local", "go.sum"), "unrelated\n")
	if in.validate() != unchanged {
		t.Fatal("a replacement module's unused go.sum invalidated the request")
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
	req.Env = append(req.Env, "GOWORK=off")
	for _, setting := range []string{"GOWORK=/other/go.work", "GOFLAGS=-overlay=elsewhere"} {
		writeTestFile(t, goenv, setting+"\n")
		var in discoveryInputs
		if in.captureConfig(req, nil) {
			t.Errorf("cached indirect configuration %s", setting)
		}
	}
	writeTestFile(t, goenv, "")
	writeTestFile(t, filepath.Join(app, "go.mod"), "replace invalid\n")
	if new(discoveryInputs).captureConfig(req, nil) {
		t.Fatal("cached an invalid main module replacement")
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
		{"member", "go.work", "go 1.25.0\nuse (\n.\n./first\n)\nreplace example.org/unused => ./other\n", "./first", "./other"},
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

// TestWorkspaceUpgrade exercises direct and transitive upgrades from a
// sibling. Once Go has selected a version, the next run should reuse it.
func TestWorkspaceUpgrade(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	work := filepath.Join(req.WD, "go.work")
	req.Env = append(req.Env, "GOWORK="+work, "WIRE_CACHE_DIR="+t.TempDir())
	writeTestFile(t, work, "go 1.25.0\nuse (\n.\n./sibling\n)\nreplace example.org/lib => ./lib\nreplace example.org/bridge => ./bridge\n")
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\n")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib\"\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/go.mod"), "module example.org/lib\ngo 1.16\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/lib.go"), "package lib\n")
	writeTestFile(t, filepath.Join(req.WD, "bridge/go.mod"), "module example.org/bridge\ngo 1.16\nrequire example.org/lib v1.2.0\n")

	listings := 0
	ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
		if label == "loader.discovery.golist.wall" && elapsed > 0 {
			listings++
		}
	})
	for _, tc := range []struct {
		require, want string
		coldListings  int
	}{
		{"lib v1.1.0", "v1.1.0", 1},
		{"lib v1.0.0", "v1.0.0", 1},
		{"bridge v1.0.0", "v1.2.0", 2},
	} {
		writeTestFile(t, filepath.Join(req.WD, "sibling/go.mod"), "module example.org/sibling\ngo 1.25.0\nrequire example.org/"+tc.require+"\n")
		for _, want := range []int{tc.coldListings, 0} {
			listings = 0
			meta, err := runGoList(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			got := meta["example.org/lib"]
			if got == nil || got.Module == nil || got.Module.Version != tc.want {
				t.Fatalf("requiring %s should select lib %s, got %+v", tc.require, tc.want, got)
			}
			if listings != want {
				t.Errorf("requiring %s used %d listings, want %d", tc.require, listings, want)
			}
		}
	}
}

// TestModuleDirectoryAlias allows Go to report a symlink to a module, but
// rejects the same path once it refers to another checkout.
func TestModuleDirectoryAlias(t *testing.T) {
	req := moduleRequest(t, ".")
	link := filepath.Join(t.TempDir(), "checkout")
	if err := os.Symlink(req.WD, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nreplace example.org/lib => ./lib\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/go.mod"), "module example.org/lib\ngo 1.25.0\n")
	var inputs discoveryInputs
	if !inputs.captureConfig(req, nil) {
		t.Fatal("could not capture module settings")
	}
	modules := []*goListModule{
		{Path: "example.org/app", Main: true, Dir: link},
		{Path: "example.org/lib", Replace: &goListModule{Dir: filepath.Join(link, "lib")}},
	}
	check := func(linked bool) {
		t.Helper()
		for _, mod := range modules {
			meta := map[string]*packageMeta{mod.Path: {Module: mod}}
			if inputs.matchesModules(meta, nil) != linked {
				t.Errorf("module %s with original checkout %t was misidentified", mod.Path, linked)
			}
		}
	}
	check(true)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	check(false)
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
	if !inputs.matchesModules(meta, nil) {
		t.Fatal("unrelated version-specific replacement affected selection")
	}
	m.Version = "v1.0.2"
	if inputs.matchesModules(meta, nil) {
		t.Fatal("accepted the temporary version")
	}
	previous := &goListModule{Path: m.Path, Version: "v1.0.1"}
	if inputs.matchesModules(meta, map[string]*packageMeta{m.Path: {Module: previous}}) {
		t.Fatal("two different selections confirmed a transitive version")
	}
	delete(inputs.required, m.Path)
	m.Version = "v1.0.1"
	m.Replace = &goListModule{Path: "example.org/fork", Version: "v1.2.0"}
	if !inputs.matchesModules(meta, nil) {
		t.Fatal("rejected the matching versioned replacement")
	}
	m.Replace.Version = "v1.2.1"
	if inputs.matchesModules(meta, nil) {
		t.Fatal("accepted the wrong replacement version")
	}
}
