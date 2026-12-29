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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestDiscoveryCachePathIncludesGoEnvironment(t *testing.T) {
	root := t.TempDir()
	cacheDir := tempCacheDirForTest(t, "wire-discovery-env-")
	base := []string{
		"WIRE_CACHE_DIR=" + cacheDir,
		"GOOS=linux",
		"GOARCH=amd64",
		"GOWORK=off",
	}
	pathFor := func(env []string) string {
		t.Helper()
		path, err := discoveryCachePath(goListRequest{WD: root, Env: env, Patterns: []string{"./..."}})
		if err != nil {
			t.Fatalf("discoveryCachePath: %v", err)
		}
		return path
	}
	basePath := pathFor(base)
	for _, test := range []struct {
		name   string
		update string
	}{
		{name: "GOOS", update: "GOOS=windows"},
		{name: "GOARCH", update: "GOARCH=386"},
		{name: "GOARM64", update: "GOARM64=v8.1"},
		{name: "GOWORK", update: "GOWORK=" + filepath.Join(root, "go.work")},
		{name: "CGO_ENABLED", update: "CGO_ENABLED=1"},
		{name: "GOFLAGS", update: "GOFLAGS=-tags=extra"},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := replaceTestEnv(base, test.update)
			if got := pathFor(env); got == basePath {
				t.Fatalf("discovery cache path did not change for %q", test.update)
			}
		})
	}
}

func TestDiscoveryCacheInvalidatesOnTargetOSChange(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/ostest\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(root, "platform", "linux.go"), "//go:build linux\n\npackage platform\n\nfunc Name() string { return \"linux\" }\n")
	writeTestFile(t, filepath.Join(root, "platform", "windows.go"), "//go:build windows\n\npackage platform\n\nfunc Name() string { return \"windows\" }\n")
	cacheDir := tempCacheDirForTest(t, "wire-discovery-os-")

	load := func(goos string) map[string]*packages.Package {
		t.Helper()
		env := discoveryTestEnv(t, cacheDir, "GOOS="+goos, "GOARCH=amd64", "CGO_ENABLED=0", "GOWORK=off")
		result, err := loadRootGraphCustom(context.Background(), RootLoadRequest{
			WD:       root,
			Env:      env,
			Patterns: []string{"./platform"},
			NeedDeps: true,
		})
		if err != nil {
			t.Fatalf("loadRootGraphCustom(GOOS=%s): %v", goos, err)
		}
		return rootPackages(result)
	}

	linuxPkg := load("linux")["example.com/ostest/platform"]
	if linuxPkg == nil || !hasFileSuffix(linuxPkg.GoFiles, "linux.go") {
		t.Fatalf("GOOS=linux GoFiles = %v, want linux.go", linuxPkg)
	}
	windowsPkg := load("windows")["example.com/ostest/platform"]
	if windowsPkg == nil || !hasFileSuffix(windowsPkg.GoFiles, "windows.go") {
		t.Fatalf("GOOS=windows GoFiles = %v, want windows.go", windowsPkg)
	}
}

func TestDiscoveryCacheInvalidatesOnNewWildcardPackage(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/newpkg\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(root, "one", "one.go"), "package one\n\nfunc F() {}\n")
	cacheDir := tempCacheDirForTest(t, "wire-discovery-newpkg-")
	load := func() map[string]*packages.Package {
		t.Helper()
		env := discoveryTestEnv(t, cacheDir, "GOWORK=off")
		result, err := loadRootGraphCustom(context.Background(), RootLoadRequest{
			WD:       root,
			Env:      env,
			Patterns: []string{"./..."},
			NeedDeps: true,
		})
		if err != nil {
			t.Fatalf("loadRootGraphCustom: %v", err)
		}
		return rootPackages(result)
	}

	first := load()
	if first["example.com/newpkg/one"] == nil {
		t.Fatalf("first load packages = %v, want one", first)
	}
	if first["example.com/newpkg/two"] != nil {
		t.Fatalf("first load unexpectedly included two")
	}

	writeTestFile(t, filepath.Join(root, "two", "two.go"), "package two\n\nfunc F() {}\n")
	second := load()
	if second["example.com/newpkg/two"] == nil {
		t.Fatalf("second load packages = %v, want newly added two", second)
	}
}

func TestDiscoveryCacheInvalidatesOnIgnoredGoFileEdit(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/ignorepkg\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(root, "p", "p.go"), "package p\n\nfunc A() {}\n")
	writeTestFile(t, filepath.Join(root, "p", "ignored.go"), "//go:build ignore\n\npackage p\n\nfunc B() {}\n")
	cacheDir := tempCacheDirForTest(t, "wire-discovery-ignored-")
	load := func() *packages.Package {
		t.Helper()
		env := discoveryTestEnv(t, cacheDir, "GOWORK=off")
		result, err := loadRootGraphCustom(context.Background(), RootLoadRequest{
			WD:       root,
			Env:      env,
			Patterns: []string{"./p"},
			NeedDeps: true,
		})
		if err != nil {
			t.Fatalf("loadRootGraphCustom: %v", err)
		}
		return rootPackages(result)["example.com/ignorepkg/p"]
	}

	first := load()
	if first == nil {
		t.Fatal("first load did not find p")
	}
	if hasFileSuffix(first.GoFiles, "ignored.go") {
		t.Fatalf("first load GoFiles = %v, want ignored.go excluded", first.GoFiles)
	}

	writeTestFile(t, filepath.Join(root, "p", "ignored.go"), "package p\n\nfunc B() {}\n")
	second := load()
	if second == nil {
		t.Fatal("second load did not find p")
	}
	if !hasFileSuffix(second.GoFiles, "ignored.go") {
		t.Fatalf("second load GoFiles = %v, want ignored.go included", second.GoFiles)
	}
}

func TestDiscoveryCacheInvalidatesOnARM64FeatureLevel(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/armfeature\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(root, "arm", "low.go"), "//go:build !arm64.v8.1\n\npackage arm\n\nfunc Low() int { return 1 }\n")
	writeTestFile(t, filepath.Join(root, "arm", "high.go"), "//go:build arm64.v8.1\n\npackage arm\n\nfunc High() int { return 2 }\n")
	cacheDir := tempCacheDirForTest(t, "wire-discovery-arm64-")
	load := func(goarm64 string) *packages.Package {
		t.Helper()
		env := discoveryTestEnv(t, cacheDir, "GOOS=linux", "GOARCH=arm64", "GOARM64="+goarm64)
		result, err := loadRootGraphCustom(context.Background(), RootLoadRequest{
			WD:       root,
			Env:      env,
			Patterns: []string{"./arm"},
			NeedDeps: true,
		})
		if err != nil {
			t.Fatalf("loadRootGraphCustom(GOARM64=%s): %v", goarm64, err)
		}
		return rootPackages(result)["example.com/armfeature/arm"]
	}

	low := load("v8.0")
	if low == nil || !hasFileSuffix(low.GoFiles, "low.go") || hasFileSuffix(low.GoFiles, "high.go") {
		t.Fatalf("GOARM64=v8.0 GoFiles = %v, want only low.go", low)
	}
	high := load("v8.1")
	if high == nil || !hasFileSuffix(high.GoFiles, "high.go") || hasFileSuffix(high.GoFiles, "low.go") {
		t.Fatalf("GOARM64=v8.1 GoFiles = %v, want only high.go", high)
	}
}

func TestDiscoveryCacheInvalidatesOnGOENVChange(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/goenvcache\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(root, "arch", "amd64.go"), "//go:build amd64\n\npackage arch\n\nfunc Arch() int { return 1 }\n")
	writeTestFile(t, filepath.Join(root, "arch", "arm64.go"), "//go:build arm64\n\npackage arch\n\nfunc Arch() int { return 2 }\n")
	goenv := filepath.Join(t.TempDir(), "goenv")
	writeTestFile(t, goenv, "GOARCH=amd64\n")
	cacheDir := tempCacheDirForTest(t, "wire-discovery-goenv-")
	load := func(goenvPath string) *packages.Package {
		t.Helper()
		env := discoveryTestEnv(t, cacheDir, "GOOS=linux", "GOENV="+goenvPath)
		result, err := loadRootGraphCustom(context.Background(), RootLoadRequest{
			WD:       root,
			Env:      env,
			Patterns: []string{"./arch"},
			NeedDeps: true,
		})
		if err != nil {
			t.Fatalf("loadRootGraphCustom: %v", err)
		}
		return rootPackages(result)["example.com/goenvcache/arch"]
	}

	first := load(goenv)
	if first == nil || !hasFileSuffix(first.GoFiles, "amd64.go") {
		t.Fatalf("first load GoFiles = %v, want only amd64.go", first)
	}
	writeTestFile(t, goenv, "GOARCH=arm64\n")
	second := load(goenv)
	if second == nil || !hasFileSuffix(second.GoFiles, "arm64.go") {
		t.Fatalf("after GOENV update, GoFiles = %v, want only arm64.go", second.GoFiles)
	}
}

func TestDiscoveryGOENVPath(t *testing.T) {
	wd := t.TempDir()
	explicit := filepath.Join(t.TempDir(), "env")
	path, disabled := discoveryGOENVPath(goListRequest{WD: wd, Env: []string{"GOENV=" + explicit}})
	if disabled || path != explicit {
		t.Fatalf("explicit GOENV path = (%q, %v), want (%q, false)", path, disabled, explicit)
	}
	if _, disabled := discoveryGOENVPath(goListRequest{WD: wd, Env: []string{"GOENV=off"}}); !disabled {
		t.Fatal("GOENV=off was not reported as disabled")
	}
	relative := "custom-env"
	path, disabled = discoveryGOENVPath(goListRequest{WD: wd, Env: []string{"GOENV=" + relative}})
	if disabled || path != canonicalLoaderPath(filepath.Join(wd, relative)) {
		t.Fatalf("relative GOENV path = (%q, %v), want (%q, false)", path, disabled, filepath.Join(wd, relative))
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		want := canonicalLoaderPath(filepath.Join(dir, "go", "env"))
		path, disabled = discoveryGOENVPath(goListRequest{WD: wd, Env: os.Environ()})
		if disabled || path != want {
			t.Fatalf("default GOENV path = (%q, %v), want (%q, false)", path, disabled, want)
		}
	}
}

func TestDiscoveryCacheInvalidatesWhenExcludedPackageBecomesActive(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/excluded\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(root, "one", "one.go"), "package one\n\nfunc One() {}\n")
	excludedPath := filepath.Join(root, "future", "future.go")
	writeTestFile(t, excludedPath, "//go:build ignore\n\npackage future\n\nfunc Future() {}\n")
	cacheDir := tempCacheDirForTest(t, "wire-discovery-excluded-")
	env := discoveryTestEnv(t, cacheDir, "GOWORK=off")
	load := func() map[string]*packages.Package {
		t.Helper()
		result, err := loadRootGraphCustom(context.Background(), RootLoadRequest{
			WD:       root,
			Env:      env,
			Patterns: []string{"./..."},
			NeedDeps: true,
		})
		if err != nil {
			t.Fatalf("loadRootGraphCustom: %v", err)
		}
		return rootPackages(result)
	}

	first := load()
	if first["example.com/excluded/one"] == nil {
		t.Fatalf("first load packages = %v, want one", first)
	}
	if first["example.com/excluded/future"] != nil {
		t.Fatalf("first load unexpectedly included future")
	}
	req := goListRequest{WD: root, Env: env, Patterns: []string{"./..."}, NeedDeps: true, SkipCompiled: true}
	if _, ok := readDiscoveryCache(req); !ok {
		t.Fatal("expected warm discovery cache entry for excluded package fixture")
	}

	writeTestFile(t, excludedPath, "//go:build wireinject\n\npackage future\n\nfunc Future() {}\n")
	second := load()
	if second["example.com/excluded/future"] == nil {
		t.Fatalf("second load packages = %v, want newly active future", second)
	}
}

func TestDiscoveryCacheTracksPartialWildcardSiblings(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/partial\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(root, "foo", "foo.go"), "package foo\n\nfunc Foo() {}\n")
	cacheDir := tempCacheDirForTest(t, "wire-discovery-partial-")
	load := func() map[string]*packages.Package {
		t.Helper()
		env := discoveryTestEnv(t, cacheDir, "GOWORK=off")
		result, err := loadRootGraphCustom(context.Background(), RootLoadRequest{
			WD:       root,
			Env:      env,
			Patterns: []string{"./foo..."},
			NeedDeps: true,
		})
		if err != nil {
			t.Fatalf("loadRootGraphCustom: %v", err)
		}
		return rootPackages(result)
	}

	first := load()
	if first["example.com/partial/foo"] == nil {
		t.Fatalf("first load packages = %v, want foo", first)
	}
	if first["example.com/partial/foobar"] != nil {
		t.Fatalf("first load unexpectedly included foobar")
	}

	writeTestFile(t, filepath.Join(root, "foobar", "foobar.go"), "package foobar\n\nfunc Foo() {}\n")
	second := load()
	if second["example.com/partial/foobar"] == nil {
		t.Fatalf("second load packages = %v, want foobar matched by ./foo...", second)
	}
}

func TestDiscoveryCacheCachesPartialWildcardWithMissingPrefixDir(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/noprefix\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(root, "foobar", "foobar.go"), "package foobar\n\nfunc Foo() {}\n")
	cacheDir := tempCacheDirForTest(t, "wire-discovery-noprefix-")
	env := discoveryTestEnv(t, cacheDir, "GOWORK=off")
	result, err := loadRootGraphCustom(context.Background(), RootLoadRequest{
		WD:       root,
		Env:      env,
		Patterns: []string{"./foo..."},
		NeedDeps: true,
	})
	if err != nil {
		t.Fatalf("loadRootGraphCustom: %v", err)
	}
	if rootPackages(result)["example.com/noprefix/foobar"] == nil {
		t.Fatalf("packages = %v, want foobar matched by ./foo...", rootPackages(result))
	}
	req := goListRequest{WD: root, Env: env, Patterns: []string{"./foo..."}, NeedDeps: true, SkipCompiled: true}
	if _, ok := readDiscoveryCache(req); !ok {
		t.Fatal("expected discovery cache entry even though the partial prefix directory does not exist")
	}
}

func TestDiscoveryCacheCachesMissingWildcardRoot(t *testing.T) {
	root := t.TempDir()
	env := discoveryTestEnv(t, tempCacheDirForTest(t, "wire-discovery-missing-"), "GOWORK=off")
	req := goListRequest{
		WD:       root,
		Env:      env,
		Patterns: []string{"./future/..."},
		NeedDeps: true,
	}
	entry, err := buildDiscoveryCacheEntry(req, map[string]*packageMeta{})
	if err != nil {
		t.Fatalf("buildDiscoveryCacheEntry: %v", err)
	}
	if !validateDiscoveryCacheEntry(entry) {
		t.Fatal("missing root cache entry should be valid before the directory exists")
	}
	writeTestFile(t, filepath.Join(root, "future", "future.go"), "package future\n")
	if validateDiscoveryCacheEntry(entry) {
		t.Fatal("cache entry stayed valid after the missing root directory appeared")
	}
}

func TestDiscoveryPatternRoot(t *testing.T) {
	wd := filepath.Join(t.TempDir(), "workspace")
	parent := filepath.Dir(wd)
	for _, test := range []struct {
		pattern string
		want    string
		ok      bool
	}{
		{pattern: "./...", want: wd, ok: true},
		{pattern: "./foo...", want: wd, ok: true},
		{pattern: "./foo/...", want: filepath.Join(wd, "foo"), ok: true},
		{pattern: "./foo/bar...", want: filepath.Join(wd, "foo"), ok: true},
		{pattern: "./foo.../bar", want: wd, ok: true},
		{pattern: "../foo...", want: parent, ok: true},
		{pattern: "../foo/...", want: filepath.Join(parent, "foo"), ok: true},
		{pattern: "foo...", ok: false},
		{pattern: "foo/...", ok: false},
		{pattern: "...", ok: false},
	} {
		got, ok := discoveryPatternRoot(wd, test.pattern)
		if ok != test.ok || (ok && filepath.Clean(got) != filepath.Clean(test.want)) {
			t.Errorf("discoveryPatternRoot(%q) = (%q, %v), want (%q, %v)", test.pattern, got, ok, test.want, test.ok)
		}
	}
}

func TestDiscoveryTreeDirValidationUsesEntriesFallback(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "assets")
	writeTestFile(t, filepath.Join(dir, "a.js"), "export default 1;\n")
	hash := hashDiscoveryDirEntries(dir)
	if hash == "" {
		t.Fatal("hashDiscoveryDirEntries returned an empty hash")
	}
	meta := discoveryTreeDirMeta{Path: dir, Size: -1, ModTime: -1, EntriesHash: hash}
	if !matchesDiscoveryTreeDir(meta) {
		t.Fatal("unchanged directory entries were rejected when metadata differed")
	}
	writeTestFile(t, filepath.Join(dir, "b.js"), "export default 2;\n")
	if matchesDiscoveryTreeDir(meta) {
		t.Fatal("changed directory entries were accepted via stale metadata")
	}
}

func TestDiscoveryWildcardFindsGoPackagesInMixedLanguageTree(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/mixedtree\n\ngo 1.25.0\n")
	pluginDir := filepath.Join(root, "frontend", "node_modules", "plugin")
	writeTestFile(t, filepath.Join(pluginDir, "plugin.go"), "package plugin\n\nfunc Name() string { return \"plugin\" }\n")
	for i := 0; i < 100; i++ {
		writeTestFile(t, filepath.Join(root, "frontend", "node_modules", "assets", fmt.Sprintf("asset%03d.js", i)), "export default 1;\n")
	}
	cacheDir := tempCacheDirForTest(t, "wire-discovery-mixed-")
	env := discoveryTestEnv(t, cacheDir, "GOWORK=off")
	result, err := loadRootGraphCustom(context.Background(), RootLoadRequest{
		WD:       root,
		Env:      env,
		Patterns: []string{"./..."},
		NeedDeps: true,
	})
	if err != nil {
		t.Fatalf("loadRootGraphCustom: %v", err)
	}
	pkgPath := "example.com/mixedtree/frontend/node_modules/plugin"
	if rootPackages(result)[pkgPath] == nil {
		t.Fatalf("packages = %v, want %s", rootPackages(result), pkgPath)
	}
	req := goListRequest{WD: root, Env: env, Patterns: []string{"./..."}, NeedDeps: true, SkipCompiled: true}
	if _, ok := readDiscoveryCache(req); !ok {
		t.Fatal("expected warm discovery cache entry for mixed-language tree")
	}
}

func TestDiscoveryCacheInvalidatesOnParentWorkspaceChange(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(t *testing.T, root string)
	}{
		{
			name: "parent go.work",
			mutate: func(t *testing.T, root string) {
				writeTestFile(t, filepath.Join(root, "go.work"), "go 1.25.0\n\nuse (\n\t./app\n)\n")
			},
		},
		{
			name: "sibling module go.mod",
			mutate: func(t *testing.T, root string) {
				writeTestFile(t, filepath.Join(root, "lib", "go.mod"), "module example.com/libx\n\ngo 1.25.0\n")
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, filepath.Join(root, "go.work"), "go 1.25.0\n\nuse (\n\t./app\n\t./lib\n)\n")
			writeTestFile(t, filepath.Join(root, "app", "go.mod"), "module example.com/app\n\ngo 1.25.0\n\nrequire example.com/lib v0.0.0\n")
			writeTestFile(t, filepath.Join(root, "app", "app.go"), "package app\n\nimport \"example.com/lib\"\n\nfunc Use() { lib.F() }\n")
			writeTestFile(t, filepath.Join(root, "lib", "go.mod"), "module example.com/lib\n\ngo 1.25.0\n")
			writeTestFile(t, filepath.Join(root, "lib", "lib.go"), "package lib\n\nfunc F() {}\n")
			appDir := filepath.Join(root, "app")
			cacheDir := tempCacheDirForTest(t, "wire-discovery-workspace-")
			env := discoveryTestEnv(t, cacheDir, "GOPROXY=off", "GOSUMDB=off")
			load := func() (*RootLoadResult, error) {
				return loadRootGraphCustom(context.Background(), RootLoadRequest{
					WD:       appDir,
					Env:      env,
					Patterns: []string{"./..."},
					NeedDeps: true,
				})
			}

			first, err := load()
			if err != nil {
				t.Fatalf("first load: %v", err)
			}
			if first.Discovery == nil || first.Discovery.meta["example.com/lib"] == nil {
				t.Fatalf("first load discovery = %v, want example.com/lib", first.Discovery)
			}

			test.mutate(t, root)
			second, err := load()
			if err != nil {
				return // go list correctly rejected the changed workspace/module.
			}
			if second.Discovery != nil {
				if lib := second.Discovery.meta["example.com/lib"]; lib != nil && (lib.Error == nil || strings.TrimSpace(lib.Error.Err) == "") {
					t.Fatalf("second load reused stale discovery for example.com/lib: %+v", lib)
				}
			}
		})
	}
}

func TestDiscoveryCachePathIncludesAutoDiscoveredGoWork(t *testing.T) {
	root := t.TempDir()
	appDir := filepath.Join(root, "app")
	writeTestFile(t, filepath.Join(appDir, "go.mod"), "module example.com/app\n\ngo 1.25.0\n")
	cacheDir := tempCacheDirForTest(t, "wire-discovery-gowork-")
	env := discoveryTestEnv(t, cacheDir)
	req := goListRequest{WD: appDir, Env: env, Patterns: []string{"./..."}}

	before, err := discoveryCachePath(req)
	if err != nil {
		t.Fatalf("discoveryCachePath before go.work: %v", err)
	}
	writeTestFile(t, filepath.Join(root, "go.work"), "go 1.25.0\n\nuse (\n\t./app\n)\n")
	after, err := discoveryCachePath(req)
	if err != nil {
		t.Fatalf("discoveryCachePath after go.work: %v", err)
	}
	if before == after {
		t.Fatal("discovery cache path did not change when an auto-discovered go.work appeared")
	}
}

func discoveryTestEnv(t *testing.T, cacheDir string, updates ...string) []string {
	t.Helper()
	env := make([]string, 0, len(os.Environ())+len(updates)+3)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GOOS", "GOARCH", "GOARM64", "GOENV", "GOWORK", "GOPROXY", "GOSUMDB", "WIRE_CACHE_DIR", "WIRE_LOADER_ARTIFACTS":
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "WIRE_CACHE_DIR="+cacheDir, "WIRE_LOADER_ARTIFACTS=0")
	env = append(env, updates...)
	return env
}

func replaceTestEnv(env []string, updates ...string) []string {
	keys := make(map[string]bool, len(updates))
	for _, update := range updates {
		key, _, _ := strings.Cut(update, "=")
		keys[key] = true
	}
	out := make([]string, 0, len(env)+len(updates))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if !keys[key] {
			out = append(out, entry)
		}
	}
	return append(out, updates...)
}

func rootPackages(result *RootLoadResult) map[string]*packages.Package {
	out := make(map[string]*packages.Package, len(result.Packages))
	for _, pkg := range result.Packages {
		out[pkg.PkgPath] = pkg
	}
	return out
}

func hasFileSuffix(files []string, suffix string) bool {
	for _, file := range files {
		if strings.HasSuffix(filepath.ToSlash(file), "/"+suffix) || filepath.Base(file) == suffix {
			return true
		}
	}
	return false
}
