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
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestGenerateFromDependencySource runs generation against real downloaded
// modules. A fresh Go build cache makes an accidental compiler request visible.
func TestGenerateFromDependencySource(t *testing.T) {
	root, proxy := t.TempDir(), t.TempDir()
	writeTestModuleProxy(t, proxy, "github.com/goforj/wire", "v1.0.0", map[string]string{
		"wire.go": "package wire\nfunc Build(...any) string {return \"\"}\n",
	})
	writeTestModuleProxy(t, proxy, "example.org/dep", "v1.0.0", map[string]string{
		"model/model.go": `package model

type Box[T any] struct { Item T }
type Value = Box[int]
func (Box[T]) Read() {}
`,
		"provider.go": `package service

import (
    "example.org/dep/model"
    "strconv"
)

func New() model.Value { return model.Value{Item: len(strconv.Itoa(1))} }
func Other() model.Value { return model.Value{} }
`,
		"service.go": `package service

import "example.org/dep/model"
type Value = model.Value
`,
	})
	writeTestSourceFile(t, filepath.Join(root, "go.mod"), `module example.org/app

go 1.25.0

require (
    github.com/goforj/wire v1.0.0
    example.org/dep v1.0.0
)
`)
	writeTestSourceFile(t, filepath.Join(root, "consumer", "consumer.go"), `package consumer
import "example.org/dep/model"
func Use(value model.Box[int]) int { value.Read(); return value.Item }
`)
	const src = `//go:build wireinject

package app
import (
    "github.com/goforj/wire"
    "example.org/dep"
    "example.org/app/consumer"
)
func Init() int {wire.Build(service.New, consumer.Use);return 0}
`
	injector := filepath.Join(root, "wire.go")
	writeTestSourceFile(t, injector, src)
	env := append(os.Environ(), "GOENV=off", "GOWORK=off", "GOFLAGS=", "GOSUMDB=off", "GONOPROXY=none",
		"GOMODCACHE="+tempTestCacheDir(t), "GOPROXY="+testFileURL(proxy), "WIRE_LOADER_MODE=auto", "WIRE_LOADER_ARTIFACTS=1")
	cmd := exec.CommandContext(t.Context(), "go", "mod", "download", "github.com/goforj/wire", "example.org/dep")
	cmd.Dir, cmd.Env = root, env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("populate module cache: %v\n%s", err, out)
	}
	buildCache, wireCache := t.TempDir(), t.TempDir()
	env = append(env, "GOPROXY=off", "GOCACHE="+buildCache, "WIRE_CACHE_DIR="+wireCache)
	run := func(cache, provider string, hit bool) []byte {
		t.Helper()
		var source, cached, listed bool
		ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
			source = source || label == "generate.loader=declarations"
			cached = cached || label == "generate.output_cache=hit"
			listed = listed || label == "loader.declarations.golist.wall" || label == "loader.discovery.golist.wall" && elapsed > 0
		})
		gens, errs := Generate(ctx, root, append(env, "WIRE_OUTPUT_CACHE="+cache), []string{"."}, nil)
		if len(errs) > 0 || len(gens) != 1 || len(gens[0].Errs) > 0 {
			t.Fatalf("generation: %v, %+v", errs, gens)
		}
		if cached != hit || source == hit || listed || !bytes.Contains(gens[0].Content, []byte("service."+provider+"(")) {
			t.Fatalf("hit=%v, source=%v, listed=%v\n%s", cached, source, listed, gens[0].Content)
		}
		return gens[0].Content
	}
	want := run("0", "New", false)
	if entries, err := os.ReadDir(wireCache); err != nil || len(entries) > 0 {
		t.Fatalf("cache opt-out: %v, %v", entries, err)
	}
	if !bytes.Equal(want, run("1", "New", false)) || !bytes.Equal(want, run("1", "New", true)) {
		t.Fatal("inconsistent generated injector")
	}
	writeTestSourceFile(t, injector, strings.Replace(src, "service.New", "service.Other", 1))
	if !bytes.Equal(run("1", "Other", false), run("0", "Other", false)) {
		t.Fatal("cached declarations changed the result")
	}
	if entries, err := os.ReadDir(buildCache); err != nil || len(entries) > 0 {
		t.Fatalf("generation populated the Go build cache: %d entries, %v", len(entries), err)
	}
}
