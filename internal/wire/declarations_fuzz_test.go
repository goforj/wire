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
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// FuzzDeclarationParity compares successful declaration loads with the full Go loader.
// Each seed describes a connected DAG so that every generated provider is used.
func FuzzDeclarationParity(f *testing.F) {
	repo, err := importBenchRepoRoot()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(uint64(1))
	f.Add(uint64(42))
	f.Fuzz(func(t *testing.T, seed uint64) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		mod := fmt.Sprintf("module example.org/graph\n\ngo 1.25.0\nrequire github.com/goforj/wire v0.0.0\nreplace github.com/goforj/wire => %q\n", filepath.ToSlash(repo))
		providers, injector := providerGraph(seed)
		for name, src := range map[string]string{"go.mod": mod, "providers.go": providers, "wire.go": injector} {
			if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0644); err != nil {
				t.Fatal(err)
			}
		}
		generate := func(mode string) []byte {
			t.Helper()
			used := false
			ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
				if label == "generate.loader=declarations" {
					used = true
				}
			})
			env := append(os.Environ(), "GOENV=off", "GOWORK=off", "GOFLAGS=", "WIRE_LOADER_MODE="+mode, "WIRE_OUTPUT_CACHE=0")
			out, errs := Generate(ctx, root, env, []string{"."}, nil)
			if len(errs) != 0 || len(out) != 1 || len(out[0].Errs) != 0 || len(out[0].Content) == 0 {
				t.Fatalf("seed %d (%s): %v %+v", seed, mode, errs, out)
			}
			if used != (mode == "auto") {
				t.Fatalf("seed %d (%s): unexpected declaration path %t", seed, mode, used)
			}
			return out[0].Content
		}
		if a, b := generate("auto"), generate("fallback"); !bytes.Equal(a, b) {
			t.Fatalf("seed %d:\n%s\n%s", seed, a, b)
		}
	})
}

// providerGraph varies shared inputs, provider order, generic types, cleanup and error returns.
func providerGraph(seed uint64) (string, string) {
	r := rand.New(rand.NewPCG(seed, 1))
	var src strings.Builder
	src.WriteString("package graph\nvar node0 int\n")
	var types, names []string
	for i := range 3 + r.IntN(12) {
		typ := fmt.Sprintf("Node%d", i)
		switch r.IntN(3) {
		case 0:
			fmt.Fprintf(&src, "type %s struct{ N int }\n", typ)
		case 1:
			fmt.Fprintf(&src, "type %s[T any] struct{ N T }\n", typ)
			typ += "[int]"
		case 2:
			fmt.Fprintf(&src, "type %[1]sBase struct{ N int }\ntype %[1]s = %[1]sBase\n", typ)
		}
		var args []string
		for j, arg := range types {
			if j == i-1 || r.IntN(4) == 0 {
				args = append(args, arg)
			}
		}
		val := typ + "{}"
		if r.IntN(2) == 0 {
			typ = "*" + typ
			val = "&" + val
		}
		types = append(types, typ)
		if r.IntN(4) == 0 {
			typ += ",func()"
			val += ",func(){}"
		}
		if r.IntN(3) == 0 {
			typ += ",error"
			val += ",nil"
		}
		name := fmt.Sprintf("Provide%d", i)
		names = append(names, name)
		fmt.Fprintf(&src, "func %s(%s) (%s) {return %s}\n", name, strings.Join(args, ","), typ, val)
	}
	r.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	return src.String(), fmt.Sprintf(`//go:build wireinject

package graph
import "github.com/goforj/wire"
func Init() (out %s, cleanup func(), err error) {wire.Build(%s);return}
`, types[len(types)-1], strings.Join(names, ","))
}
