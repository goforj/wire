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
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestDeclarationPositions limits display lookups to selected files and
// leaves the full source check in charge of incomplete or changing inputs.
func TestDeclarationPositions(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "providers.go")
	d := &DiscoverySnapshot{meta: map[string]*packageMeta{"app": {GoFiles: []string{filename}}}}
	fset := token.NewFileSet()
	if names := d.DeclarationPositions(fset, "app", filename); names != nil {
		t.Fatal("accepted missing source")
	}
	writeTestFile(t, filename, "package app\nfunc (")
	if names := d.DeclarationPositions(fset, "app", filename); names != nil {
		t.Fatal("accepted malformed source")
	}
	writeTestFile(t, filename, "package app\ntype Data struct{}\nfunc New() Data {return Data{}}\nfunc (Data) New() {}\n")
	if names := d.DeclarationPositions(fset, "other", filename); names != nil {
		t.Fatal("accepted an unselected file")
	}
	names := d.DeclarationPositions(fset, "app", filename)
	if len(names) != 2 || fset.Position(names["New"]).Line != 3 || fset.Position(names["Data"]).Column != 6 {
		t.Fatalf("incorrect declaration positions: %v", names)
	}
	d.stale.Store(true)
	if names := d.DeclarationPositions(fset, "app", filename); names != nil {
		t.Fatal("accepted a stale selection")
	}
}

// TestDeclarationSources protects re-exported provider sets and local edits.
func TestDeclarationSources(t *testing.T) {
	root := t.TempDir()
	meta := map[string]*packageMeta{
		"app":                    {Imports: []string{"sets", "lib", "ordinary"}},
		"sets":                   {DepOnly: true, Imports: []string{"definitions"}},
		"definitions":            {DepOnly: true, Imports: []string{"github.com/goforj/wire"}},
		"github.com/goforj/wire": {DepOnly: true},
		"lib":                    {DepOnly: true, Imports: []string{"mutable"}},
		"mutable":                {DepOnly: true, Dir: root},
		"ordinary":               {DepOnly: true},
		"unsafe":                 {DepOnly: true},
	}
	checked := map[string]bool{"mutable": true}
	want := map[string]bool{"app": true, "sets": true, "definitions": true}
	got, err := sourcePackages(meta, root, nil, checked)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("live source: %v, %v", got, err)
	}
	meta["mutable"].sourceChanged = true
	want["lib"], want["mutable"] = true, true
	got, err = sourcePackages(meta, root, nil, checked)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("cached source: %v, %v", got, err)
	}
	meta["mutable"].sourceChanged = false
	got, err = sourcePackages(meta, root, nil, nil)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("unbuilt dependency and its importers: %v, %v", got, err)
	}
}

// TestDeclarationSelection checks that remapped sources and external targets
// can contribute Wire expressions without a compiler export.
func TestDeclarationSelection(t *testing.T) {
	root := t.TempDir()
	meta := map[string]*packageMeta{
		"target":                 {Dir: t.TempDir(), Imports: []string{"vendor/set"}, ImportMap: map[string]string{"set": "vendor/set"}},
		"vendor/set":             {DepOnly: true, Imports: []string{"github.com/goforj/wire"}},
		"github.com/goforj/wire": {DepOnly: true},
	}
	got, err := sourcePackages(meta, root, nil, nil)
	if err != nil || !reflect.DeepEqual(got, map[string]bool{"target": true, "vendor/set": true}) {
		t.Fatalf("source packages = %v, %v", got, err)
	}
	meta["vendor/set"] = nil
	if _, err := sourcePackages(meta, root, nil, nil); err == nil {
		t.Fatal("missing metadata accepted")
	}
}

// TestDeclarationTargetSizes prevents a cache miss from changing array lengths.
func TestDeclarationTargetSizes(t *testing.T) {
	req := PackageLoadRequest{Discovery: &DiscoverySnapshot{goarch: "unsupported"}}
	if _, err := targetSizes(t.Context(), req); err == nil || !strings.Contains(err.Error(), "unsupported target architecture") {
		t.Fatalf("unexpected target error: %v", err)
	}
	req = PackageLoadRequest{WD: filepath.Join(t.TempDir(), "missing")}
	if _, err := targetSizes(t.Context(), req); err == nil || !strings.Contains(err.Error(), "go env GOARCH") {
		t.Fatalf("missing target settings: %v", err)
	}
}

// TestLauncherTargetSizes checks a 32-bit target that only the launcher
// knows about. Disabling the cache must not change the provider's type.
func TestLauncherTargetSizes(t *testing.T) {
	req := moduleRequest(t, ".")
	useGoLauncher(t, &req, `#!/bin/sh
export GOOS=linux GOARCH=386 CGO_ENABLED=0
exec "$REAL_GO" "$@"
`)
	const dep = "example.org/app/provider"
	src := filepath.Join(req.WD, "provider", "types.go")
	writeTestFile(t, src, "package provider\nimport \"unsafe\"\ntype Value [unsafe.Sizeof(uintptr(0))]byte\n")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport \""+dep+"\"\nvar _ [4]byte = provider.Value{}\n")
	load := func(fresh bool) *PackageLoadResult {
		t.Helper()
		got, err := LoadPackages(t.Context(), PackageLoadRequest{
			WD: req.WD, Env: req.Env, Patterns: req.Patterns, LoaderMode: ModeAuto, FreshDiscovery: fresh,
		})
		if err != nil || len(got.Packages) != 1 {
			t.Fatalf("fresh=%t: %v, %+v", fresh, err, got)
		}
		return got
	}
	for _, fresh := range []bool{false, false, true} {
		if issues := load(fresh).Packages[0].Errors; len(issues) != 0 {
			t.Fatalf("fresh=%t: wrong type sizes: %v", fresh, issues)
		}
	}
	writeTestFile(t, src, "package provider\nconst Size uint = 1 << 40\ntype Value [Size % 3]byte\n")
	for _, fresh := range []bool{false, true} {
		result := load(fresh)
		pkg := result.Packages[0].Imports[dep]
		if pkg == nil || len(pkg.Errors) == 0 || !strings.Contains(pkg.Errors[0].Msg, "overflows") {
			t.Fatalf("fresh=%t: missing 32-bit overflow in %v", fresh, pkg)
		}
		if errs := result.Errors(t.Context(), PackageLoadRequest{WD: req.WD, Env: req.Env}); len(errs) == 0 {
			t.Fatalf("fresh=%t: invalid provider reached type matching", fresh)
		}
	}
}

// TestCrossTargetDeclarations checks the target's word size on a fresh
// selection and after an edit, including when GOENV supplies the architecture.
func TestCrossTargetDeclarations(t *testing.T) {
	req := moduleRequest(t, ".")
	file := filepath.Join(req.WD, "app.go")
	config := filepath.Join(t.TempDir(), "goenv")
	writeTestFile(t, config, "GOARCH=386\n")
	env := append(req.Env, "GOOS=linux", "GOARCH=", "CGO_ENABLED=0", "GOENV="+config, "WIRE_CACHE_DIR="+t.TempDir())
	for _, target := range []struct{ arch, width string }{{"", "4"}, {"amd64", "8"}, {"386", "4"}} {
		for _, name := range []string{"First", "Next"} {
			writeTestFile(t, file, "package app\nimport \"unsafe\"\nvar "+name+" [unsafe.Sizeof(uintptr(0))]byte\nvar _ ["+target.width+"]byte = "+name+"\n")
			got, err := LoadPackages(t.Context(), PackageLoadRequest{
				WD: req.WD, Env: append(env, "GOARCH="+target.arch), Patterns: req.Patterns, LoaderMode: ModeAuto,
			})
			if err != nil || len(got.Packages) != 1 || len(got.Packages[0].Errors) != 0 || got.FallbackReason != FallbackReasonNone {
				t.Fatalf("%s on %q: %v, %+v", name, target.arch, err, got)
			}
		}
	}
}

// TestGoListFields prevents a new packageMeta field from silently disappearing
// when discovery requests only the JSON fields consumed by Wire.
func TestGoListFields(t *testing.T) {
	var names []string
	for _, field := range reflect.VisibleFields(reflect.TypeOf(packageMeta{})) {
		if field.IsExported() && field.Tag.Get("json") != "-" {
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

// TestDeclarationModuleSources ensures a previous build cannot hide edits
// in local package bodies, even when only one importer has changed.
func TestDeclarationModuleSources(t *testing.T) {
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
		meta, _, err := listPackages(t.Context(), req)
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
		return loadInjectorDeclarations(t.Context(), PackageLoadRequest{WD: dir, Env: env, Discovery: &DiscoverySnapshot{meta: meta}})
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
	list(false, false)
	writeTestFile(t, main, "package app\nimport \"example.org/app/dep\"\nvar V = dep.New() + 1\n")
	list(false, false)
	writeTestFile(t, src, "package dep\nfunc New() int { return \"wrong\" }\n")
	loaded, err = check(list(false, false))
	if err != nil {
		t.Fatal(err)
	}
	if depPkg := loaded.Packages[0].Imports[dep]; depPkg == nil || len(depPkg.Errors) != 1 || !strings.Contains(depPkg.Errors[0].Msg, "wrong") || !loaded.Discovery.incomplete.Load() {
		t.Fatalf("dependency error was lost or cached: %+v", depPkg)
	}
	writeTestFile(t, src, "package dep\nfunc New() int { return 2 }\n")
	writeTestFile(t, main, "package app\nimport \"example.org/app/dep\"\nvar V = dep.New()\nfunc Broken() int { return \"wrong\" }\n")
	loaded, err = check(list(false, false))
	if err != nil {
		t.Fatal(err)
	}
	if issues := loaded.Packages[0].Errors; len(issues) != 1 || !strings.Contains(issues[0].Msg, "wrong") || !strings.Contains(issues[0].Pos, "app.go:4:") {
		t.Fatalf("invalid root body lost its diagnostic: %v", issues)
	}
}

// TestDeclarationUnbuiltImport verifies that checking a standard package
// works even when no compiler artifacts exist on disk.
func TestDeclarationUnbuiltImport(t *testing.T) {
	dir := canonicalLoaderPath(t.TempDir())
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.org/app\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(dir, "app.go"), "package app\nimport \"cmp\"\nvar X = cmp.Or(1, 2)\n")
	buildCache := t.TempDir()
	env := append(os.Environ(), "GOENV=off", "GOWORK=off", "GOFLAGS=", "GOCACHE="+buildCache, "WIRE_LOADER_MODE=auto", "WIRE_CACHE_DIR="+t.TempDir())
	for range 2 {
		got, err := LoadPackages(t.Context(), PackageLoadRequest{WD: dir, Env: env, Patterns: []string{"."}, LoaderMode: ModeAuto})
		if err != nil || len(got.Packages) != 1 || len(got.Packages[0].Errors) != 0 {
			t.Fatalf("unbuilt import: %+v, %v", got, err)
		}
		if m := got.Discovery.meta["cmp"]; m == nil || m.Export != "" || len(m.Declarations) == 0 {
			t.Fatalf("missing source declarations for cmp: %+v", m)
		}
	}
	if files, err := os.ReadDir(buildCache); err != nil || len(files) != 0 {
		t.Fatalf("populated compiler cache: %v, %v", files, err)
	}
}

// TestDeclarationCanceledDiscovery prevents a canceled source walk from
// retrying the same request with the full Go loader.
func TestDeclarationCanceledDiscovery(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := goListRequest{WD: t.TempDir(), Env: []string{"GOENV=off"}, Patterns: []string{"."}, SkipCompiled: true}
	if _, _, err := listPackages(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

// TestDeclarationInvalidBundle rejects unreadable types before a stale package
// can appear in the graph, even if the surrounding request decoded correctly.
func TestDeclarationInvalidBundle(t *testing.T) {
	req := moduleRequest(t, ".")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nvar V = 1\n")
	graph, err := listModule(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	meta := graph.packages
	d := &DiscoverySnapshot{meta: meta, cacheTypes: true, localTypes: declarationBundle{Data: []byte{0xff}}}
	load := PackageLoadRequest{WD: req.WD, Env: req.Env, Discovery: d}
	if _, err := loadInjectorDeclarations(t.Context(), load); err == nil || d.localTypes.Data != nil {
		t.Fatalf("invalid bundle survived: %v", err)
	}
	if _, err := loadInjectorDeclarations(t.Context(), load); err != nil || len(d.localTypes.Data) == 0 {
		t.Fatalf("could not reconstruct declarations: %v", err)
	}
	valid := d.localTypes
	for _, paths := range [][]string{nil, {"example.org/other"}} {
		d.localTypes = declarationBundle{Paths: paths, Data: valid.Data}
		if _, err := loadInjectorDeclarations(t.Context(), load); err == nil || d.localTypes.Data != nil {
			t.Fatalf("accepted mismatched package list %v: %v", paths, err)
		}
	}
}

// TestDeclarationImports verifies checked declarations share one package identity
// and that missing or unreadable declarations cannot mask a loading error.
func TestDeclarationImports(t *testing.T) {
	req := moduleRequest(t, ".")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport \"cmp\"\nvar Value = cmp.Or(0,1)\n")
	graph, err := listModule(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	meta := graph.packages
	l := newCustomTypedGraphLoader(t.Context(), PackageLoadRequest{WD: req.WD, Env: req.Env}, meta)
	if err := l.useDeclarations(PackageLoadRequest{}); err != nil {
		t.Fatal(err)
	}
	first, err := l.importDeclarations("cmp")
	if err != nil || first.Scope().Lookup("Or") == nil {
		t.Fatalf("cannot read cmp.Or: %v", err)
	}
	if again, err := l.importDeclarations("cmp"); err != nil || again != first {
		t.Fatalf("different type identity on repeated import: %v", err)
	}
	meta["removed"] = &packageMeta{Export: filepath.Join(req.WD, "missing")}
	meta["invalid"] = &packageMeta{Declarations: []byte("invalid")}
	for _, path := range []string{"missing", "example.org/app", "removed", "invalid"} {
		if _, err := l.importDeclarations(path); err == nil {
			t.Fatalf("accepted invalid export for %q", path)
		}
	}
}
