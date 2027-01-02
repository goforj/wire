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
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestInjectorRuntimeParity executes both injectors and checks the expected event trace
// independently, so the loaders cannot mask a shared cleanup or identity bug.
func TestInjectorRuntimeParity(t *testing.T) {
	repo, err := importBenchRepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", fmt.Sprintf("module example.org/runtimecheck\n\ngo 1.25.0\nrequire github.com/goforj/wire v0.0.0\nreplace github.com/goforj/wire => %q\n", filepath.ToSlash(repo)))
	write("wire.go", `//go:build wireinject

package main
import "github.com/goforj/wire"

// Init wires a diamond so both consumers must receive the same pointer.
func Init() (*Result, func(), error) {
 wire.Build(database, left, right, combine)
 return nil, nil, nil
}
`)
	write("main.go", `package main

import ("errors"; "fmt")

type DB struct{ n int }
type Left struct{ db *DB }
type Right struct{ db *DB }
type Result struct{ value int; same bool }

var failure, skip int
var sentinel = errors.New("provider failed")

// step makes cleanup observations deterministic.
func step(n int) (func(), error) {
 fmt.Printf("+%d",n)
 if n==failure{return nil,sentinel}
 if n==skip{return nil,nil}
 return func(){fmt.Printf("-%d",n)},nil
}

// database allocates a distinct nonempty object on each call.
func database() (*DB,func(),error) {c,e:=step(1);return &DB{21},c,e}

// left retains the shared dependency.
func left(db *DB) (Left,func(),error) {c,e:=step(2);return Left{db},c,e}

// right retains the shared dependency.
func right(db *DB) (Right,func(),error) {c,e:=step(3);return Right{db},c,e}

// combine exposes both the value and dependency identity.
func combine(l Left,r Right) (*Result,func(),error) {
 c,e:=step(4)
 return &Result{l.db.n+r.db.n,l.db==r.db},c,e
}

// main records successes and failures with each possible missing cleanup.
func main(){
 for failure=0;failure<=4;failure++ {
  for skip=0;skip<=4;skip++ {
   v,cleanup,err:=Init()
   if err!=nil {fmt.Printf(" failed=%t",err==sentinel && v==nil && cleanup==nil)} else {
    fmt.Printf(" got=%d shared=%t",v.value,v.same)
    cleanup()
   }
   fmt.Println()
  }
 }
}
`)
	var want bytes.Buffer
	for fail := range 5 {
		for skip := range 5 {
			last := 4
			if fail > 0 {
				last = fail
			}
			for i := 1; i <= last; i++ {
				fmt.Fprintf(&want, "+%d", i)
			}
			if fail == 0 {
				want.WriteString(" got=42 shared=true")
			} else {
				last--
			}
			for i := last; i > 0; i-- {
				if i != skip {
					fmt.Fprintf(&want, "-%d", i)
				}
			}
			if fail > 0 {
				want.WriteString(" failed=true")
			}
			want.WriteByte('\n')
		}
	}
	for _, mode := range []string{"auto", "fallback"} {
		env := append(os.Environ(), "WIRE_OUTPUT_CACHE=0", "GOENV=off", "GOWORK=off", "GOFLAGS=", "WIRE_LOADER_MODE="+mode)
		used := false
		ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
			if label == "generate.loader=declarations" {
				used = true
			}
		})
		results, errs := Generate(ctx, root, env, []string{"."}, nil)
		if len(errs) > 0 || len(results) != 1 || len(results[0].Errs) > 0 || used != (mode == "auto") {
			t.Fatalf("%s: used declarations=%t errors=%v results=%+v", mode, used, errs, results)
		}
		write("wire_gen.go", string(results[0].Content))
		cmd := exec.CommandContext(ctx, "go", "run", ".")
		cmd.Dir = root
		cmd.Env = env
		got, err := cmd.CombinedOutput()
		if err != nil || !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("%s: %v\ngot:\n%s\nwant:\n%s", mode, err, got, want.Bytes())
		}
	}
}
