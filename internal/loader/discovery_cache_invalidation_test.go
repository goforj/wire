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
		case "GOWORK", "GOPROXY", "GOSUMDB", "WIRE_CACHE_DIR", "WIRE_LOADER_ARTIFACTS":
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
