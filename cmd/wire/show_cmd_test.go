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

package main

import (
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/goforj/wire/internal/wire"
)

// TestShowDeclaredOutputType keeps a consumer's alias from changing the displayed
// output name depending on which provider the graph traversal visits first.
func TestShowDeclaredOutputType(t *testing.T) {
	root := t.TempDir()
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	const src = `package app

import "github.com/goforj/wire"

type Service struct{}
type Handle = Service
type Runner interface { Run() }
func (*Service) Run() {}
func New() *Service { return nil }
func Use(*Handle) int { return 0 }
var Set = wire.NewSet(New, Use, wire.Bind(new(Runner), new(*Service)))
`
	mod := fmt.Sprintf("module example.com/app\ngo 1.25.0\nrequire github.com/goforj/wire v0.0.0\nreplace github.com/goforj/wire => %s\n", strconv.Quote(filepath.ToSlash(repo)))
	for name, body := range map[string]string{"go.mod": mod, "app.go": src} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(), "GOWORK=off", "WIRE_CACHE_DIR="+t.TempDir(), "GOFLAGS=", "GOENV=off")
	key := wire.ProviderSetID{ImportPath: "example.com/app", VarName: "Set"}
	want := map[string]bool{"*example.com/app.Service": true, "example.com/app.Runner": true, "int": true}
	for _, mode := range []string{"auto", "fallback"} {
		info, errs := wire.Load(t.Context(), root, append(env, "WIRE_LOADER_MODE="+mode), "", []string{"."})
		if len(errs) != 0 || info.Sets[key] == nil {
			t.Fatalf("load %s: %v", mode, errs)
		}
		for range 32 {
			got := make(map[string]bool)
			groups, _ := gather(info, key)
			for _, group := range groups {
				group.outputs.Iterate(func(typ types.Type, _ any) {
					got[types.TypeString(typ, nil)] = true
				})
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("displayed outputs in %s mode: %v, want %v", mode, got, want)
			}
		}
	}
}
