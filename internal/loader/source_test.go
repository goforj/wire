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
	"bytes"
	"context"
	"errors"
	"go/parser"
	"go/scanner"
	"go/types"
	"go/version"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// sourceFixture keeps module files separate from the application so the same
// import can be checked as a dependency and reused across injector edits.
func sourceFixture(t *testing.T) *customTypedGraphLoader {
	t.Helper()
	req := moduleRequest(t, ".")
	dir := t.TempDir()
	const app = "example.org/app"
	const dep = "example.org/dep"
	meta := map[string]*packageMeta{
		app:             {ImportPath: app, Name: "app", Dir: req.WD, Imports: []string{dep}},
		dep:             {ImportPath: dep, Name: "dep", Dir: dir, DepOnly: true, Imports: []string{dep + "/model", dep + "/native"}},
		dep + "/model":  {ImportPath: dep + "/model", Name: "model", Dir: filepath.Join(dir, "model"), DepOnly: true},
		dep + "/native": {ImportPath: dep + "/native", Name: "native", Dir: filepath.Join(dir, "native"), DepOnly: true, CgoFiles: []string{"native.go"}, Imports: []string{"C"}},
	}
	for path, src := range map[string]string{
		app: `package app
import "example.org/dep"
type Reader interface { Read() int }
var _ Reader = dep.New()
`,
		dep: `package dep
import "example.org/dep/model"
import "example.org/dep/native"
func New() model.Value { return native.New() }
`,
		dep + "/model": `package model
type Value struct{}
type alias = Value
type hidden = alias
func (hidden) Read() int { return 42 }
`,
	} {
		m := meta[path]
		m.GoFiles = []string{filepath.Join(m.Dir, m.Name+".go")}
		writeTestFile(t, m.GoFiles[0], src)
	}
	return newCustomTypedGraphLoader(t.Context(), PackageLoadRequest{WD: req.WD, Env: req.Env}, meta)
}

// TestDependencyReleaseTag keeps Go's file selection authoritative without
// allowing a tag that even the active toolchain cannot satisfy.
func TestDependencyReleaseTag(t *testing.T) {
	for _, active := range []string{"go1.98", "go1.99"} {
		l := sourceFixture(t)
		l.activeGo = func() projectGo { return projectGo{GOVERSION: active} }
		path := l.meta["example.org/dep"].GoFiles[0]
		writeTestFile(t, path, `//go:build go1.99

package dep
import "example.org/dep/model"
func New() model.Value { return model.Value{} }
`)
		err := l.checkSourceGraph()
		if active == "go1.98" {
			if err == nil || !strings.Contains(err.Error(), "requires newer Go version") {
				t.Fatalf("accepted a future release tag: %v", err)
			}
		} else if err != nil || len(l.packages["example.org/app"].Errors) != 0 {
			t.Fatalf("active release tag: %v", err)
		}
	}
}

// TestDependencyLanguageVersions exercises cases where rewriting expressions
// or dropping method type parameters would give the wrong dependency API.
func TestDependencyLanguageVersions(t *testing.T) {
	for _, tc := range []struct{ since, src string }{
		{"go1.26", "var P = new(new(int))\nvar Check **int = P"},
		{"go1.27", `type Box[A any] struct{}
func (b Box[A]) Map[B ~[]A](x B) B { return x }
var Check = Box[int]{}.Map([]int{1})`},
	} {
		t.Run(tc.since, func(t *testing.T) {
			l := sourceFixture(t)
			l.activeGo = func() projectGo { return projectGo{GOVERSION: "go1.27.5"} }
			writeTestFile(t, l.meta["example.org/dep"].GoFiles[0], "package dep\n"+tc.src+"\n")
			writeTestFile(t, l.meta["example.org/app"].GoFiles[0], "package app\nimport \"example.org/dep\"\nvar _ = dep.Check\n")
			err := l.checkSourceGraph()
			if version.Compare(runtime.Version(), tc.since) >= 0 {
				if err != nil || len(l.packages["example.org/app"].Errors) != 0 {
					t.Fatalf("valid dependency: %v", err)
				}
				return
			}
			var parse scanner.ErrorList
			var check types.Error
			if !errors.As(err, &parse) && !errors.As(err, &check) {
				t.Fatalf("lost checker error: %v", err)
			}
			for _, want := range []string{"dep.go:", runtime.Version(), "go1.27.5", "rebuild Wire"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("missing %q in %v", want, err)
				}
			}
		})
	}
}

// TestRebuildHint avoids blaming toolchain selection for ordinary type errors
// when the project uses an older, identical or unknown Go language version.
func TestRebuildHint(t *testing.T) {
	l := newCustomTypedGraphLoader(t.Context(), PackageLoadRequest{WD: filepath.Join(t.TempDir(), "missing")}, nil)
	if got := l.rebuildHint(); got != "" {
		t.Errorf("unexpected guidance after failed Go query: %s", got)
	}
	for _, active := range []string{"", "go1.24.0", runtime.Version(), version.Lang(runtime.Version()) + ".999"} {
		l := customTypedGraphLoader{activeGo: func() projectGo { return projectGo{GOVERSION: active} }}
		if got := l.rebuildHint(); got != "" {
			t.Errorf("active %q: unexpected %s", active, got)
		}
	}
}

// TestRebuildMessage keeps the suggested command pinned and avoids guessing
// which release a local build or a custom executable came from.
func TestRebuildMessage(t *testing.T) {
	const path = "github.com/goforj/wire/cmd/wire"
	info := &debug.BuildInfo{Path: path, Main: debug.Module{Path: "github.com/goforj/wire", Version: "v1.5.0"}}
	active := projectGo{GOVERSION: "go1.27.5"}
	got := active.rebuildMessage("go1.25.1", info)
	cmd := "GOTOOLCHAIN=go1.27.5 go install " + path + "@v1.5.0"
	if runtime.GOOS == "windows" {
		cmd = `cmd /c "set GOTOOLCHAIN=go1.27.5&& go install ` + path + `@v1.5.0"`
	}
	if !strings.HasSuffix(got, "\n"+cmd) {
		t.Errorf("unexpected command: %s", got)
	}
	cross := projectGo{GOVERSION: "go1.27.5", GOOS: "linux", GOARCH: "amd64", GOHOSTOS: "darwin", GOHOSTARCH: "arm64"}
	if msg := cross.rebuildMessage("go1.25.1", info); !strings.Contains(msg, "GOOS=darwin") || !strings.Contains(msg, "GOARCH=arm64") {
		t.Errorf("command would build Wire for the target: %s", msg)
	}
	if msg := active.rebuildMessage("go1.25.1", nil); strings.Contains(msg, "go install") {
		t.Errorf("unexpected command without build info: %s", msg)
	}
	for _, replacement := range []debug.Module{{Path: "../wire"}, {Path: "example.org/fork", Version: "v1.0.0"}} {
		info.Main.Replace = &replacement
		if msg := active.rebuildMessage("go1.25.1", info); strings.Contains(msg, "go install") {
			t.Errorf("upstream command would discard %s: %s", replacement.Path, msg)
		}
	}
	info.Main.Replace = nil
	for _, tc := range []struct{ path, release, active string }{
		{path, "(devel)", "go1.27.5"},
		{path, "v1.5.0+dirty", "go1.27.5"},
		{"example.org/other", "v1.5.0", "go1.27.5"},
		{path, "v1.5.0", "go1.27.5-custom"},
	} {
		info.Path, info.Main.Version = tc.path, tc.release
		active.GOVERSION = tc.active
		if msg := active.rebuildMessage("go1.25.1", info); strings.Contains(msg, "go install") {
			t.Errorf("unexpected command for %+v: %s", tc, msg)
		}
	}
}

// TestCheckedTypeErrors prevents a failed import or parser from being
// misreported as a type error in the injector.
func TestCheckedTypeErrors(t *testing.T) {
	issue := packages.Error{Kind: packages.TypeError, Msg: "wrong return type"}
	dep := types.NewPackage("dep", "dep")
	dep.MarkComplete()
	meta := &packageMeta{Imports: []string{"unsafe", "dep"}}
	for _, tc := range []struct {
		name string
		dep  *packages.Package
		kind packages.ErrorKind
		want bool
	}{
		{"complete", &packages.Package{Types: dep}, packages.TypeError, true},
		{"parse error", &packages.Package{Types: dep}, packages.ParseError, false},
		{"missing", nil, packages.TypeError, false},
		{"no types", &packages.Package{}, packages.TypeError, false},
		{"incomplete", &packages.Package{Types: types.NewPackage("dep", "dep")}, packages.TypeError, false},
		{"broken", &packages.Package{Types: dep, Errors: []packages.Error{issue}}, packages.TypeError, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := &packages.Package{
				Imports: map[string]*packages.Package{"dep": tc.dep},
				Errors:  []packages.Error{{Kind: tc.kind}},
			}
			if tc.kind == packages.TypeError {
				root.TypeErrors = []types.Error{{Msg: issue.Msg}}
			}
			if got := checkedTypeErrors(root, meta); got != tc.want {
				t.Fatalf("checkedTypeErrors = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReceiverName keeps aliases and methods indexed by the same base type.
func TestReceiverName(t *testing.T) {
	for _, tc := range []struct {
		expr, name string
		indexed    bool
	}{
		{"(Value)", "Value", false},
		{"(*Entry)", "Entry", false},
		{"*Box[T]", "Box", true},
		{"(*Pair[K, V])", "Pair", true},
		{"C.int", "", false},
		{"*other.Box[Item]", "", false},
		{"[]Item", "", false},
	} {
		x, err := parser.ParseExpr(tc.expr)
		if err != nil {
			t.Fatal(err)
		}
		if name, indexed := receiverName(x); name != tc.name || indexed != tc.indexed {
			t.Errorf("receiverName(%s) = (%q, %t), want (%q, %t)", tc.expr, name, indexed, tc.name, tc.indexed)
		}
	}
}

// TestSourceGraphAliasMethods checks that a method declared on an unexported
// alias remains visible through its public receiver, including cached imports.
func TestSourceGraphAliasMethods(t *testing.T) {
	for _, cache := range []bool{false, true} {
		l := sourceFixture(t)
		if cache {
			l.reusable = make(map[string]*types.Package)
		}
		if err := l.checkSourceGraph(); err != nil {
			t.Fatal(err)
		}
		if errs := l.packages["example.org/app"].Errors; len(errs) != 0 {
			t.Fatalf("missing method through a private alias: %v", errs)
		}
		const dep = "example.org/dep"
		if l.stats.localFilesRead != 1 || l.stats.externalFilesRead != 2 || l.stats.packages != 3 {
			t.Fatalf("source stats: %+v", l.stats)
		}
		if len(l.meta) != 2 || (len(l.meta[dep].Declarations) > 0) != cache {
			t.Fatalf("cache=%v: retained %v", cache, l.meta)
		}
		if cache {
			fresh := newCustomTypedGraphLoader(t.Context(), PackageLoadRequest{WD: l.workspace}, l.meta)
			if err := fresh.useDeclarations(PackageLoadRequest{FreshDiscovery: true}); err != nil {
				t.Fatal(err)
			}
			app, err := fresh.loadPackage("example.org/app")
			if err != nil {
				t.Fatal(err)
			}
			if len(app.Errors) != 0 {
				t.Fatalf("missing method after reloading declarations: %v", app.Errors)
			}
		}
	}
}

// TestGroupedDeclarations keeps implicit expressions, iota offsets, shared
// initializers and methods reached through an alias in the same type block.
func TestGroupedDeclarations(t *testing.T) {
	l := sourceFixture(t)
	writeTestFile(t, l.meta["example.org/dep"].GoFiles[0], `package dep
const (
	start = iota + 2
	_
	Size
)
type (
	Value [Size]byte
	hidden = Value
)
func (hidden) Read() int { return Size }
var (
	a, b = 1, Value{}
	Public = b
)
`)
	writeTestFile(t, l.meta["example.org/app"].GoFiles[0], `package app
import "example.org/dep"
var _ [4]byte = dep.Public
var _ interface { Read() int } = dep.Public
`)
	if err := l.checkSourceGraph(); err != nil {
		t.Fatal(err)
	}
	if errs := l.packages["example.org/app"].Errors; len(errs) != 0 {
		t.Fatalf("grouped declarations changed type: %v", errs)
	}
}

// TestExternalCgoDeclarations distinguishes a call in an imported function
// body from an API whose types actually depend on native headers.
func TestExternalCgoDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name, declaration string
		native            bool
	}{
		{"body only", "", false},
		{"unreachable type", "type unused C.int", false},
		{"private aliases", "type (count = C.int\n size = C.size_t)", false},
		{"private alias chain", "type count = C.int\ntype value = count", false},
		{"field name", "type count = C.int\ntype Meter struct{ count int }", false},
		{"parameter name", "type count = C.int\nfunc Total(count int) int", false},
		{"receiver name", "type count = C.int\ntype Meter struct{}\nfunc (count Meter) Total() int", false},
		{"method name", "type count = C.int\ntype Meter struct{}\nfunc (Meter) count() int", false},
		{"selector name", "type count = C.int\ntype Meter struct{ count int }\nvar Total = Meter{}.count", false},
		{"selector operand", "var meter struct{ count C.int }\nvar Total = meter.count", true},
		{"field name and type", "type count = C.int\ntype Meter struct{ count count }", true},
		{"embedded type", "type count = C.int\ntype Meter struct{ count }", true},
		{"private instance", "type Box[T any] struct{ Value T }\ntype unused = Box[C.int]", false},
		{"private pointer to instance", "type Pair[K, V any] struct{}\ntype unused = *Pair[int, C.int]", false},
		{"unrelated grouped alias", "type (Public struct{}\nunused = C.int)", false},
		{"unrelated grouped variable", "var (Public = 1\nunused = C.count())", false},
		{"grouped alias in API", "type (Public struct{ Value count }\ncount = C.int)", true},
		{"grouped variable in API", "var (Public = value\nvalue = C.count())", true},
		{"shared initializer", "var Public, private = 1, C.count()", true},
		{"exported instance", "type Box[T any] struct{ Value T }\ntype Count = Box[C.int]", true},
		{"instance in signature", "type Box[T any] struct{ Value T }\ntype count = Box[C.int]\nfunc Total() count", true},
		{"exported alias", "type Count = C.int", true},
		{"exported alias chain", "type count = C.int\ntype Count = count", true},
		{"alias in signature", "type count = C.int\nfunc Total() count", true},
		{"inferred variable", "var Count = C.count()", true},
		{"private field", "type Meter struct{ value C.int }", true},
		{"transitive type", "type count C.int\ntype Meter struct{ Value count }", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := sourceFixture(t)
			l.reusable = make(map[string]*types.Package)
			m := l.meta["example.org/dep"]
			m.Imports = []string{"C", "example.org/dep/model"}
			m.CgoFiles, m.GoFiles = m.GoFiles, nil
			writeTestFile(t, m.CgoFiles[0], `package dep
import "C"
import "example.org/dep/model"
func New() model.Value { C.count(); return model.Value{} }
`+tc.declaration)
			err := l.checkSourceGraph()
			if tc.native {
				if !errors.Is(err, errNative) || len(m.Declarations) != 0 {
					t.Fatalf("native declarations cached or not requested: %v", err)
				}
			} else if err != nil || len(m.Declarations) == 0 || len(l.packages["example.org/app"].Errors) != 0 {
				t.Fatalf("could not cache the Go signature: %v", err)
			}
		})
	}
}

// TestSourceGraphDiagnostics keeps a type error on the affected package
// without allowing the incomplete package to supply cached declarations.
func TestSourceGraphDiagnostics(t *testing.T) {
	l := sourceFixture(t)
	const app = "example.org/app"
	writeTestFile(t, l.meta[app].GoFiles[0], "package app\nimport _ \"example.org/dep\"\nfunc bad() { missing() }\n")
	l.reusable = make(map[string]*types.Package)
	if err := l.checkSourceGraph(); err != nil {
		t.Fatal(err)
	}
	if issues := l.packages[app].Errors; len(issues) != 1 || !strings.Contains(issues[0].Msg, "undefined: missing") || l.reusable[app] != nil {
		t.Fatalf("invalid source retained: %v, %v", issues, l.reusable[app])
	}
}

// TestSourceGraphFailure ensures an incomplete graph cannot seed the cache
// or remove metadata before reporting the error.
func TestSourceGraphFailure(t *testing.T) {
	const app, dep = "example.org/app", "example.org/dep"
	for _, test := range []struct {
		name   string
		change func(*customTypedGraphLoader)
	}{
		{"missing", func(l *customTypedGraphLoader) { delete(l.meta, dep) }},
		{"nil", func(l *customTypedGraphLoader) { l.meta[dep] = nil }},
		{"metadata error", func(l *customTypedGraphLoader) { l.meta[dep].Error = &goListError{Err: "missing package"} }},
		{"external target", func(l *customTypedGraphLoader) { l.meta[dep].DepOnly = false }},
		{"cycle", func(l *customTypedGraphLoader) { l.meta[dep].Imports = append(l.meta[dep].Imports, app) }},
		{"local cgo", func(l *customTypedGraphLoader) { l.meta[app].CgoFiles = []string{"cgo.go"} }},
		{"required cgo", func(l *customTypedGraphLoader) { l.meta[dep].CgoFiles = []string{"cgo.go"} }},
		{"stale imports", func(l *customTypedGraphLoader) { l.meta[dep].Imports = nil }},
		{"no source", func(l *customTypedGraphLoader) { l.meta[dep].GoFiles = nil }},
		{"unreadable", func(l *customTypedGraphLoader) { l.meta[dep].GoFiles[0] += ".missing" }},
		{"syntax", func(l *customTypedGraphLoader) { writeTestFile(t, l.meta[dep].GoFiles[0], "package dep\nfunc New(") }},
		{"type error", func(l *customTypedGraphLoader) {
			writeTestFile(t, l.meta[dep].GoFiles[0], "package dep\nfunc New() Unknown { panic(0) }\n")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			l := sourceFixture(t)
			test.change(l)
			before := len(l.meta)
			l.reusable = make(map[string]*types.Package)
			if err := l.checkSourceGraph(); err == nil {
				t.Fatal("incomplete graph accepted")
			}
			if len(l.meta) != before || len(l.packages) > 0 || len(l.reusable) > 0 {
				t.Fatal("partially committed source graph")
			}
			for _, m := range l.meta {
				if m != nil && len(m.Declarations) > 0 {
					t.Fatal("partially committed dependency")
				}
			}
		})
	}
	l := sourceFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	l.ctx = ctx
	if err := l.checkSourceGraph(); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

// TestOutlineByteData limits the asset optimization to byte slices whose
// literal count cannot affect type identity or an array bound.
func TestOutlineByteData(t *testing.T) {
	const header = "package asset\nvar Font = []byte{"
	body := strings.Repeat("0xFe, 0x00,\n", 6000)
	src := header + body + "}\n"
	original := []byte(src)
	if got := string(outlineByteData(original)); got != header+"}\n" {
		t.Fatalf("asset reduced to %d bytes", len(got))
	}
	if string(original) != src {
		t.Fatal("outlining an asset mutated the input snapshot")
	}
	for name, s := range map[string]string{
		"short":          header + "0x00,}",
		"directive":      "//go:build linux\n" + src,
		"position":       "//line foo.go:10\n" + src,
		"block position": "/*line foo.go:10*/" + src,
		"array":          strings.Replace(src, "[]", "[12000]", 1),
		"inferred":       strings.Replace(src, "[]", "[...]", 1),
		"alias":          strings.Replace(src, "byte", "uint8", 1),
		"shadow":         strings.Replace(src, "Font", "byte", 1),
		"extra":          src + "var X = len(Font)\n",
		"missing brace":  header + body,
		"overflow":       header + body + "0x100,}",
		"malformed":      header + body + "0xgg,}",
		"scanner":        "/*\x00*/" + src,
	} {
		if !bytes.Equal(outlineByteData([]byte(s)), []byte(s)) {
			t.Errorf("rewrote %s source", name)
		}
	}
}
