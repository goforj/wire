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
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/goforj/wire/internal/loader"
)

func TestOutputCacheKeySeparatesTargets(t *testing.T) {
	wd := t.TempDir()
	root := &packages.Package{PkgPath: "example.com/targetfixture"}
	opts := &GenerateOptions{}
	key := func(target loader.Target) string {
		t.Helper()
		got, _, err := outputCacheKeyForTarget(wd, opts, root, target)
		if err != nil {
			t.Fatalf("outputCacheKeyForTarget: %v", err)
		}
		return got
	}
	linuxAMD64 := key(loader.Target{GOOS: "linux", GOARCH: "amd64"})
	if got := key(loader.Target{GOOS: "linux", GOARCH: "386"}); got == linuxAMD64 {
		t.Fatal("linux/386 and linux/amd64 share an output cache key")
	}
	if got := key(loader.Target{GOOS: "windows", GOARCH: "amd64"}); got == linuxAMD64 {
		t.Fatal("windows/amd64 and linux/amd64 share an output cache key")
	}
}

func TestGenerateOutputCacheRespectsTarget(t *testing.T) {
	appDir := writeTargetFixture(t)
	cacheDir := tempTestCacheDir(t)
	generate := func(goarch string) ([]GenerateResult, []error) {
		t.Helper()
		env := targetFixtureEnv(t, cacheDir, "GOOS=linux", "GOARCH="+goarch, "WIRE_OUTPUT_CACHE=1", "WIRE_LOADER_ARTIFACTS=1")
		return Generate(context.Background(), appDir, env, []string{"."}, &GenerateOptions{})
	}

	for attempt := 1; attempt <= 2; attempt++ {
		gens, errs := generate("amd64")
		if len(errs) != 0 {
			t.Fatalf("amd64 attempt %d: Generate errors = %v", attempt, errs)
		}
		if len(gens) != 1 || len(gens[0].Errs) != 0 {
			t.Fatalf("amd64 attempt %d: generated results = %+v", attempt, gens)
		}
		if !strings.Contains(string(gens[0].Content), "func Init() int") {
			t.Fatalf("amd64 attempt %d: unexpected content:\n%s", attempt, gens[0].Content)
		}
	}
	envAMD64 := targetFixtureEnv(t, cacheDir, "GOOS=linux", "GOARCH=amd64", "WIRE_OUTPUT_CACHE=1", "WIRE_LOADER_ARTIFACTS=1")
	if _, _, _, hit := prepareGenerateOutputCache(context.Background(), appDir, envAMD64, []string{"."}, &GenerateOptions{}); !hit {
		t.Fatal("expected warm output cache after amd64 generation")
	}

	gens, errs := generate("386")
	if errText := targetErrorsText(gens, errs); !strings.Contains(errText, "invalid array length") {
		t.Fatalf("386 generation errors = %q, want invalid array length; generated = %+v", errText, gens)
	}
}

func TestGenerateHonorsTargetFromGOENV(t *testing.T) {
	appDir := writeTargetFixture(t)
	goenv := filepath.Join(t.TempDir(), "goenv")
	writeTestSourceFile(t, goenv, "GOARCH=386\n")
	cacheDir := tempTestCacheDir(t)
	env := targetFixtureEnv(t, cacheDir, "GOOS=linux", "GOENV="+goenv, "WIRE_OUTPUT_CACHE=1", "WIRE_LOADER_ARTIFACTS=1")

	gens, errs := Generate(context.Background(), appDir, env, []string{"."}, &GenerateOptions{})
	if errText := targetErrorsText(gens, errs); !strings.Contains(errText, "invalid array length") {
		t.Fatalf("GOENV GOARCH=386 generation errors = %q, want invalid array length; generated = %+v", errText, gens)
	}
}

func writeTargetFixture(t *testing.T) string {
	t.Helper()
	wireStubDir := filepath.Join(t.TempDir(), "wirestub")
	writeTestSourceFile(t, filepath.Join(wireStubDir, "go.mod"), "module github.com/goforj/wire\n\ngo 1.25.0\n")
	writeTestSourceFile(t, filepath.Join(wireStubDir, "wire.go"), `package wire

// ProviderSet is a marker type.
type ProviderSet struct{}

// NewSet creates a provider set.
func NewSet(...interface{}) ProviderSet { return ProviderSet{} }

// Build marks an injector.
func Build(...interface{}) string { return "" }
`)
	appDir := filepath.Join(t.TempDir(), "app")
	writeTestSourceFile(t, filepath.Join(appDir, "go.mod"), `module example.com/targetfixture

go 1.25.0

require github.com/goforj/wire v0.0.0

replace github.com/goforj/wire => `+filepath.ToSlash(wireStubDir)+"\n")
	writeTestSourceFile(t, filepath.Join(appDir, "wire.go"), `//go:build wireinject

package fixture

import "github.com/goforj/wire"

var A [1 << 40]byte

func Provide() int { return len(A) }

func Init() int { wire.Build(Provide); return 0 }
`)
	return appDir
}

func targetFixtureEnv(t *testing.T, cacheDir string, updates ...string) []string {
	t.Helper()
	keys := make(map[string]bool, len(updates)+8)
	for _, key := range []string{
		"GOOS", "GOARCH", "GOENV", "GOWORK", "GOPROXY", "GOSUMDB",
		"WIRE_CACHE_DIR", "WIRE_OUTPUT_CACHE", "WIRE_LOADER_ARTIFACTS",
	} {
		keys[key] = true
	}
	env := make([]string, 0, len(os.Environ())+len(updates)+8)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !keys[key] {
			env = append(env, entry)
		}
	}
	env = append(env,
		"GOPROXY=off",
		"GOSUMDB=off",
		"GOWORK=off",
		"WIRE_CACHE_DIR="+cacheDir,
		"WIRE_LOADER_ARTIFACTS=0",
	)
	env = append(env, updates...)
	return env
}

func targetErrorsText(gens []GenerateResult, errs []error) string {
	var b strings.Builder
	for _, err := range errs {
		b.WriteString(err.Error())
		b.WriteByte('\n')
	}
	for _, gen := range gens {
		for _, err := range gen.Errs {
			b.WriteString(err.Error())
			b.WriteByte('\n')
		}
	}
	return b.String()
}
