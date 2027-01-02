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

package wire

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestGenerateWarmArtifactsExternalProviderSet needs both the expression
// behind a downloaded provider set and the types shared with its importers.
func TestGenerateWarmArtifactsExternalProviderSet(t *testing.T) {
	root := t.TempDir()
	proxyDir := t.TempDir()
	wireStubDir := filepath.Join(t.TempDir(), "wirestub")
	appDir := filepath.Join(root, "app")
	goCacheDir := tempTestCacheDir(t)
	goModCacheDir := tempTestCacheDir(t)
	wireCacheDir := tempTestCacheDir(t)

	writeTestModuleProxy(t, proxyDir, "example.com/extdep", "v1.0.0", map[string]string{
		"extdep.go": `package extdep

import "github.com/goforj/wire"

// Thing is provided by the external package.
type Thing struct{}

// NewThing creates Thing.
func NewThing() Thing { return Thing{} }

// Set is a provider set.
var Set = wire.NewSet(NewThing)
`,
		"adapter/adapter.go": `package adapter

import "example.com/extdep"

// Use consumes the value provided by extdep.NewThing.
func Use(extdep.Thing) string { return "ok" }
`,
		"bundle/bundle.go": `package bundle

import "example.com/extdep"

// Set re-exports a provider set without importing Wire directly.
var Set = extdep.Set
`,
	})

	writeTestSourceFile(t, filepath.Join(wireStubDir, "go.mod"), "module github.com/goforj/wire\n\ngo 1.25.0\n")
	writeTestSourceFile(t, filepath.Join(wireStubDir, "wire.go"), `package wire

// ProviderSet is a marker type.
type ProviderSet struct{}

// NewSet creates a provider set.
func NewSet(...interface{}) ProviderSet { return ProviderSet{} }

// Build marks an injector.
func Build(...interface{}) string { return "" }
`)
	writeTestSourceFile(t, filepath.Join(appDir, "go.mod"), fmt.Sprintf(`module example.com/app

go 1.25.0

require (
	example.com/extdep v1.0.0
	github.com/goforj/wire v0.0.0
)

replace github.com/goforj/wire => %s
`, filepath.ToSlash(wireStubDir)))
	writeTestSourceFile(t, filepath.Join(appDir, "app.go"), `package main

import (
	"example.com/extdep/adapter"
	"example.com/extdep/bundle"
)

var (
	_ = adapter.Use
	_ = bundle.Set
)
`)
	writeTestSourceFile(t, filepath.Join(appDir, "wire.go"), `//go:build wireinject

package main

import (
	"example.com/extdep/adapter"
	"example.com/extdep/bundle"
	"github.com/goforj/wire"
)

// Init builds the result from the re-exported set.
func Init() string { wire.Build(bundle.Set, adapter.Use); return "" }
`)

	env := append(os.Environ(),
		"HOME="+t.TempDir(),
		"GOPROXY="+testFileURL(proxyDir),
		"GOSUMDB=off",
		"GOCACHE="+goCacheDir,
		"GOMODCACHE="+goModCacheDir,
		"WIRE_CACHE_DIR="+wireCacheDir,
		"WIRE_LOADER_ARTIFACTS=1",
		"WIRE_OUTPUT_CACHE=0",
		"GOWORK=off",
	)
	cmd := exec.Command("go", "mod", "tidy")
	cmd.Dir = appDir
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go mod tidy: %v\n%s", err, out)
	}

	env = append(env, "WIRE_LOADER_MODE=auto", "GOPROXY=off")
	for attempt, cache := range []string{"0", "1", "1"} {
		if attempt == 2 {
			path := filepath.Join(appDir, "wire.go")
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			writeTestSourceFile(t, path, strings.Replace(string(src), "func Init()", "func Updated()", 1))
		}
		var source, legacy bool
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			source = source || label == "generate.loader=declarations"
			legacy = legacy || label == "generate.load"
		})
		gens, errs := Generate(ctx, appDir, append(env, "WIRE_OUTPUT_CACHE="+cache), []string{"."}, nil)
		if len(errs) != 0 {
			t.Fatalf("attempt %d: Generate errors = %v", attempt, errs)
		}
		if len(gens) != 1 {
			t.Fatalf("attempt %d: generated %d results, want 1", attempt, len(gens))
		}
		if len(gens[0].Errs) != 0 {
			t.Fatalf("attempt %d: package errors = %v", attempt, gens[0].Errs)
		}
		if !bytes.Contains(gens[0].Content, []byte("adapter.Use")) {
			t.Fatalf("attempt %d: generated content missing adapter.Use:\n%s", attempt, gens[0].Content)
		}
		if legacy || !source || !bytes.Contains(gens[0].Content, []byte("extdep.NewThing()")) ||
			attempt == 2 && !bytes.Contains(gens[0].Content, []byte("func Updated()")) {
			t.Fatalf("attempt %d: source=%v legacy=%v\n%s", attempt, source, legacy, gens[0].Content)
		}
	}
}

func testFileURL(path string) string {
	slashed := filepath.ToSlash(path)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return "file://" + slashed
}

func writeTestSourceFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// tempTestCacheDir returns a temporary directory whose contents can be made
// writable again before cleanup; Go module caches contain read-only files.
func tempTestCacheDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() {
				_ = os.Chmod(path, 0o755)
			} else {
				_ = os.Chmod(path, 0o644)
			}
			return nil
		})
	})
	return dir
}

func writeTestModuleProxy(t *testing.T, proxyDir, modulePath, version string, files map[string]string) {
	t.Helper()
	base := filepath.Join(proxyDir, filepath.FromSlash(modulePath), "@v")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	modFile := "module " + modulePath + "\n\ngo 1.19\n"
	writeTestSourceFile(t, filepath.Join(base, version+".mod"), modFile)
	writeTestSourceFile(t, filepath.Join(base, version+".info"), fmt.Sprintf("{\"Version\":%q,\"Time\":\"2024-01-01T00:00:00Z\"}\n", version))
	writeTestSourceFile(t, filepath.Join(base, "list"), version+"\n")

	zipPath := filepath.Join(base, version+".zip")
	zipFile, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zipFile)
	moduleRoot := modulePath + "@" + version
	add := func(name, content string) {
		w, err := zw.Create(moduleRoot + "/" + filepath.ToSlash(name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	add("go.mod", modFile)
	for name, content := range files {
		add(name, content)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipFile.Close(); err != nil {
		t.Fatal(err)
	}
}
