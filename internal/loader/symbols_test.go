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
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// TestDeclarationSources protects re-exported provider sets and local edits.
func TestDeclarationSources(t *testing.T) {
	root := t.TempDir()
	meta := map[string]*packageMeta{
		"app":                    {Export: "app", Imports: []string{"sets", "lib", "ordinary"}},
		"sets":                   {Export: "sets", Imports: []string{"definitions"}},
		"definitions":            {Export: "definitions", Imports: []string{"github.com/goforj/wire"}},
		"github.com/goforj/wire": {Export: "marker"},
		"lib":                    {Export: "lib", Imports: []string{"mutable"}},
		"mutable":                {Export: "mutable", Dir: root},
		"ordinary":               {Export: "ordinary"},
		"unsafe":                 {},
	}
	want := map[string]bool{"app": true, "sets": true, "definitions": true}
	got, err := sourcePackages(meta, root, nil)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("live source: %v, %v", got, err)
	}
	meta["mutable"].sourceChanged = true
	want["lib"], want["mutable"] = true, true
	got, err = sourcePackages(meta, root, nil)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("cached source: %v, %v", got, err)
	}
	meta["mutable"] = &packageMeta{Dir: root, GoFiles: []string{"local.go"}}
	got, err = sourcePackages(meta, root, nil)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("unbuilt dependency and its importers: %v, %v", got, err)
	}
}

// TestDeclarationFallback requires authoritative metadata before using exports.
func TestDeclarationFallback(t *testing.T) {
	root := t.TempDir()
	for name, m := range map[string]*packageMeta{
		"nil entry":              nil,
		"missing export":         {},
		"compiler error":         {Export: "pkg", Error: &goListError{Err: "bad body"}},
		"unbuilt without files":  {Dir: root},
		"unbuilt external":       {Dir: t.TempDir(), GoFiles: []string{"a.go"}},
		"unbuilt cgo":            {Dir: root, GoFiles: []string{"a.go"}, CgoFiles: []string{"c.go"}},
		"unbuilt remap":          {Dir: root, GoFiles: []string{"a.go"}, ImportMap: map[string]string{"p": "vendor/p"}},
		"local cgo":              {Export: "pkg", Dir: root, CgoFiles: []string{"native.go"}},
		"external cgo with sets": {Export: "pkg", Imports: []string{"github.com/goforj/wire"}, CgoFiles: []string{"native.go"}},
		"remapped":               {Export: "pkg", Imports: []string{"github.com/goforj/wire"}, ImportMap: map[string]string{"foo": "vendor/foo"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := sourcePackages(map[string]*packageMeta{"pkg": m}, root, nil); err == nil {
				t.Fatal("expected full loader")
			}
		})
	}
}

// TestDeclarationTargetSizes prevents a cache miss from changing array lengths.
func TestDeclarationTargetSizes(t *testing.T) {
	for _, tc := range []struct {
		env  []string
		want bool
	}{
		{[]string{"GOENV=off"}, true},
		{[]string{"GOENV=custom"}, false},
		{[]string{"GOARCH=" + runtime.GOARCH}, true},
		{[]string{"GOARCH=other", "GOENV=off"}, false},
	} {
		if got := nativeDeclarationSizes(tc.env); got != tc.want {
			t.Errorf("%v: got %t, want %t", tc.env, got, tc.want)
		}
	}
}

// TestGoListFields prevents a new packageMeta field from silently disappearing
// when discovery requests only the JSON fields consumed by Wire.
func TestGoListFields(t *testing.T) {
	var names []string
	for _, field := range reflect.VisibleFields(reflect.TypeOf(packageMeta{})) {
		if field.IsExported() {
			names = append(names, field.Name)
		}
	}
	if got := strings.Join(names, ","); got != goListFields {
		t.Fatalf("go list fields = %s, packageMeta uses %s", goListFields, got)
	}
}

// TestVersionedTargetBodies exercises an injector outside the workspace.
// A versioned replacement is immutable, but Wire still needs the target's calls.
func TestVersionedTargetBodies(t *testing.T) {
	wd := canonicalLoaderPath(t.TempDir())
	dir := canonicalLoaderPath(t.TempDir())
	path := filepath.Join(dir, "inject.go")
	writeTestFile(t, path, "package app\nfunc Provide() int { return 1 }\nfunc Inject() int { return Provide() }\n")
	const target = "example.org/original"
	meta := map[string]*packageMeta{
		target: {Name: "app", ImportPath: target, Dir: dir, GoFiles: []string{path}, Export: "unused",
			Module: &goListModule{Replace: &goListModule{Dir: dir, Version: "v1.0.0"}}},
	}
	for _, declarations := range []bool{false, true} {
		l := newCustomTypedGraphLoader(t.Context(), PackageLoadRequest{WD: wd}, meta)
		if declarations {
			l.source = map[string]bool{target: true}
		}
		pkg, err := l.loadPackage(target)
		if err != nil {
			t.Fatal(err)
		}
		provider := pkg.Types.Scope().Lookup("Provide")
		found := false
		for _, obj := range pkg.TypesInfo.Uses {
			found = found || obj == provider
		}
		if provider == nil || !found {
			t.Fatalf("target call missing with declarations=%t", declarations)
		}
	}
}

// TestDeclarationBuildPlan exercises Go's real build cache, including a stale
// importer. A missing local export requires body checking, never a root stub.
func TestDeclarationBuildPlan(t *testing.T) {
	dir := canonicalLoaderPath(t.TempDir())
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.org/app\n\ngo 1.25.0\n")
	const root = "example.org/app"
	const dep = root + "/dep"
	src := filepath.Join(dir, "dep", "dep.go")
	writeTestFile(t, src, "package dep\nfunc New() int { return 1 }\n")
	main := filepath.Join(dir, "app.go")
	writeTestFile(t, main, "package app\nimport \"example.org/app/dep\"\nvar V = dep.New()\n")
	env := append(os.Environ(), "GOCACHE="+t.TempDir(), "GOFLAGS=", "GOWORK=off", "GOENV=off", "WIRE_LOADER_MODE=auto")
	req := goListRequest{WD: dir, Env: env, Patterns: []string{"."}, SkipCompiled: true}
	list := func(wantRoot, wantDep bool) map[string]*packageMeta {
		t.Helper()
		meta, err := listPackages(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		for path, want := range map[string]bool{root: wantRoot, dep: wantDep} {
			m := meta[path]
			if m == nil || m.Error != nil || (m.Export != "") != want {
				t.Fatalf("want export for %s = %t, got %+v", path, want, m)
			}
		}
		return meta
	}
	check := func(meta map[string]*packageMeta) (*PackageLoadResult, error) {
		t.Helper()
		return LoadInjectorDeclarations(t.Context(), PackageLoadRequest{WD: dir, Env: env, Discovery: &DiscoverySnapshot{meta: meta}})
	}
	unbuilt := list(false, false)
	loaded, err := check(unbuilt)
	if err != nil || len(loaded.Packages) != 1 || loaded.Packages[0].Types == nil || loaded.Packages[0].Types.Scope().Lookup("V") == nil {
		t.Fatalf("missing result from unbuilt sources: %v, %v", loaded, err)
	}
	if imported := loaded.Packages[0].Imports[dep]; imported == nil || imported.Types == nil || imported.TypesInfo != nil {
		t.Fatal("ordinary dependency must provide checked types without retaining expression maps")
	}
	unbuilt[root].GoFiles = []string{filepath.Join(dir, "removed.go")}
	if _, err := check(unbuilt); err == nil {
		t.Fatal("accepted root source removed during discovery")
	}
	req.Env = append(env, "WIRE_LOADER_MODE=custom")
	list(true, true)
	req.Env = env
	list(true, true)
	writeTestFile(t, main, "package app\nimport \"example.org/app/dep\"\nvar V = dep.New() + 1\n")
	list(false, true)
	writeTestFile(t, src, "package dep\nfunc New() int { return \"wrong\" }\n")
	if _, err := check(list(false, false)); err == nil {
		t.Fatal("invalid dependency body accepted during declaration analysis")
	}
	writeTestFile(t, src, "package dep\nfunc New() int { return 2 }\n")
	writeTestFile(t, main, "package app\nimport \"example.org/app/dep\"\nvar V = dep.New()\nfunc Broken() int { return \"wrong\" }\n")
	if _, err := check(list(false, false)); err == nil {
		t.Fatal("invalid root body accepted during declaration analysis")
	}
}

// TestDeclarationMissingExternalExport requires Go to build an uncached
// standard library package before Wire trusts its declarations.
func TestDeclarationMissingExternalExport(t *testing.T) {
	dir := canonicalLoaderPath(t.TempDir())
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.org/app\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(dir, "app.go"), "package app\nimport \"cmp\"\nvar X = cmp.Or(1, 2)\n")
	env := append(os.Environ(), "GOENV=off", "GOWORK=off", "GOFLAGS=", "GOCACHE="+t.TempDir(), "WIRE_LOADER_MODE=auto")
	meta, err := listPackages(t.Context(), goListRequest{WD: dir, Env: env, Patterns: []string{"."}, SkipCompiled: true})
	if err != nil {
		t.Fatal(err)
	}
	if m := meta["cmp"]; m == nil || m.Error != nil || m.Export == "" {
		t.Fatalf("missing export for cmp: %+v", m)
	} else if _, err := os.Stat(m.Export); err != nil {
		t.Fatal(err)
	}
}

// TestDeclarationCanceledPlan prevents a canceled request from retrying with
// a real build when the plan cannot complete.
func TestDeclarationCanceledPlan(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := goListRequest{WD: t.TempDir(), Env: []string{"GOENV=off"}, Patterns: []string{"."}, SkipCompiled: true}
	if _, err := listPackages(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}
