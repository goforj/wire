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
	"go/token"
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
	got, err := sourcePackages(meta, root)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("live source: %v, %v", got, err)
	}
	meta["mutable"].sourceChanged = true
	want["lib"], want["mutable"] = true, true
	got, err = sourcePackages(meta, root)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("cached source: %v, %v", got, err)
	}
}

// TestDeclarationFallback requires authoritative metadata before using exports.
func TestDeclarationFallback(t *testing.T) {
	root := t.TempDir()
	for name, m := range map[string]*packageMeta{
		"nil entry":              nil,
		"missing export":         {},
		"compiler error":         {Export: "pkg", Error: &goListError{Err: "bad body"}},
		"local cgo":              {Export: "pkg", Dir: root, CgoFiles: []string{"native.go"}},
		"external cgo with sets": {Export: "pkg", Imports: []string{"github.com/goforj/wire"}, CgoFiles: []string{"native.go"}},
		"remapped":               {Export: "pkg", Imports: []string{"github.com/goforj/wire"}, ImportMap: map[string]string{"foo": "vendor/foo"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := sourcePackages(map[string]*packageMeta{"pkg": m}, root); err == nil {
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
		l := newCustomTypedGraphLoader(t.Context(), wd, nil, token.NewFileSet(), meta, map[string]struct{}{target: {}}, nil, 0)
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
