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
)

// TestDeclarationBuildSupported verifies that file selection is delegated when Go controls it.
func TestDeclarationBuildSupported(t *testing.T) {
	root := t.TempDir()
	for _, v := range []string{"GOFLAGS=-tags=other", "GOARCH=other", "GOOS=other", "CGO_ENABLED=other", "GO111MODULE=off", "GOWORK=custom.work"} {
		if declarationBuildSupported(root, []string{v}) {
			t.Errorf("accepted %s", v)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "go.work"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if declarationBuildSupported(root, nil) {
		t.Fatal("missed parent workspace")
	}
	if !declarationBuildSupported(root, []string{"GOWORK=off", "GOFLAGS=-p=4"}) {
		t.Fatal("explicit single-module build rejected")
	}
}

// TestDeclarationFallback checks that incomplete inputs never reach the solver.
func TestDeclarationFallback(t *testing.T) {
	root := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.org/app\n\ngo 1.25.0\n")
	for _, tc := range []struct{ name, pattern, src, reason string }{
		{"absolute", root, "", "nonlocal pattern"},
		{"partial", "./app...", "", "partial wildcard"},
		{"parent", "./../other", "", "outside module"},
		{"empty", ".", "var unused int", "requires full declaration analysis"},
		{"duplicate", ".", "var a int\nvar a int", "duplicate package declaration"},
		{"cgo", ".", `import "C"`, "requires full imports"},
		{"dot", ".", `import . "github.com/goforj/wire"`, "requires full imports"},
		{"bad import", ".", `import "../other"`, "invalid import path"},
		{"method", ".", "import \"github.com/goforj/wire\"\nfunc (a A) Inject(){wire.Build()}", "additional declarations"},
		{"blank", ".", "import \"github.com/goforj/wire\"\nvar _ = 1\nfunc Inject(){wire.Build()}", "blank declaration"},
		{"alignment", ".", `import (u "unsafe"; "github.com/goforj/wire")
func Inject() [u.Alignof(*new(Data))]byte {wire.Build()}`, "requires full declaration analysis"},
		{"offset", ".", `import ("unsafe"; "github.com/goforj/wire")
func Inject() [unsafe.Offsetof(d.Field)]byte {wire.Build()}`, "requires full declaration analysis"},
		{"legacy", ".", "import \"github.com/goforj/wire\"\nfunc Inject(){wire.Build((App{}))}", "requires full declaration analysis"},
		{"fields", ".", "import \"github.com/goforj/wire\"\nfunc Inject(){wire.Build(wire.FieldsOf(new(App),\"*\"))}", "requires full declaration analysis"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write("app.go", "package app\n"+tc.src+"\n")
			_, err := LoadInjectorDeclarations(t.Context(), PackageLoadRequest{WD: root, Env: []string{"GOWORK=off"}, Patterns: []string{tc.pattern}})
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("got %v, want %s", err, tc.reason)
			}
		})
	}
}
