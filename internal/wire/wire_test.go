// Copyright 2018 The Wire Authors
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
	"context"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io/ioutil"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
	"golang.org/x/tools/go/packages"
)

var record = flag.Bool("record", false, "whether to run tests against cloud resources and record the interactions")

func TestWire(t *testing.T) {
	const testRoot = "testdata"
	testdataEnts, err := ioutil.ReadDir(testRoot) // ReadDir sorts by name.
	if err != nil {
		t.Fatal(err)
	}
	// The marker function package source is needed to have the test cases
	// type check. loadTestCase places this file at the well-known import path.
	wireGo, err := ioutil.ReadFile(filepath.Join("..", "..", "wire.go"))
	if err != nil {
		t.Fatal(err)
	}
	tests := make([]*testCase, 0, len(testdataEnts))
	for _, ent := range testdataEnts {
		name := ent.Name()
		if !ent.IsDir() || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		test, err := loadTestCase(filepath.Join(testRoot, name), wireGo)
		if err != nil {
			t.Error(err)
			continue
		}
		tests = append(tests, test)
	}

	var goToolPath string
	if *record {
		goToolPath = filepath.Join(build.Default.GOROOT, "bin", "go")
		if _, err := os.Stat(goToolPath); err != nil {
			t.Fatal("go toolchain not available:", err)
		}
	}
	ctx := context.Background()
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			// Materialize a temporary GOPATH directory.
			gopath, err := ioutil.TempDir("", "wire_test")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(gopath)
			gopath, err = filepath.EvalSymlinks(gopath)
			if err != nil {
				t.Fatal(err)
			}
			if err := test.materialize(gopath); err != nil {
				t.Fatal(err)
			}
			wd := filepath.Join(gopath, "src", "example.com")
			env := append(os.Environ(), "GOPATH="+gopath)
			patterns := []string{test.pkg}
			opts := &GenerateOptions{Header: test.header}
			declarations := false
			timed := WithTiming(ctx, func(label string, _ time.Duration) {
				if label == "generate.loader=declarations" {
					declarations = true
				}
			})
			gens, errs := Generate(timed, wd, env, patterns, opts)
			if declarations {
				t.Log("generated from declarations")
				full, loadErrs := Generate(ctx, wd, append(env, "WIRE_LOADER_MODE=fallback"), patterns, opts)
				if len(loadErrs) != 0 || len(full) != 1 || len(full[0].Errs) != 0 || len(gens) != 1 || !bytes.Equal(gens[0].Content, full[0].Content) {
					t.Fatalf("declaration and full generation differ: %v, full=%+v, declarations=%+v", loadErrs, full, gens)
				}
			}
			var gen GenerateResult
			if len(gens) > 1 {
				t.Fatalf("got %d generated files, want 0 or 1", len(gens))
			}
			if len(gens) == 1 {
				gen = gens[0]
				if len(gen.Errs) > 0 {
					errs = append(errs, gen.Errs...)
				}
				if len(gen.Content) > 0 {
					defer t.Logf("wire_gen.go:\n%s", gen.Content)
				}
			}
			if len(errs) > 0 {
				gotErrStrings := make([]string, len(errs))
				for i, e := range errs {
					t.Log(e.Error())
					gotErrStrings[i] = scrubError(gopath, e.Error())
				}
				gotErrStrings = filterLegacyCompilerErrors(gotErrStrings)
				if !test.wantWireError {
					t.Fatal("Did not expect errors. To -record an error, create want/wire_errs.txt.")
				}
				if *record {
					wireErrsFile := filepath.Join(testRoot, test.name, "want", "wire_errs.txt")
					if err := ioutil.WriteFile(wireErrsFile, []byte(strings.Join(gotErrStrings, "\n\n")), 0666); err != nil {
						t.Fatalf("failed to write wire_errs.txt file: %v", err)
					}
				} else {
					if diff := cmp.Diff(gotErrStrings, test.wantWireErrorStrings); diff != "" {
						t.Errorf("Errors didn't match expected errors from wire_errors.txt:\n%s", diff)
					}
				}
				return
			}
			if test.wantWireError {
				t.Fatal("wire succeeded; want error")
			}
			outPathSane := true
			if prefix := gopath + string(os.PathSeparator) + "src" + string(os.PathSeparator); !strings.HasPrefix(gen.OutputPath, prefix) {
				outPathSane = false
				t.Errorf("suggested output path = %q; want to start with %q", gen.OutputPath, prefix)
			}

			if *record {
				// Record ==> Build the generated Wire code,
				// check that the program's output matches the
				// expected output, save wire output on
				// success.
				if !outPathSane {
					return
				}
				if err := gen.Commit(); err != nil {
					t.Fatalf("failed to write wire_gen.go to test GOPATH: %v", err)
				}
				if err := goBuildCheck(goToolPath, gopath, test); err != nil {
					t.Fatalf("go build check failed: %v", err)
				}
				testdataWireGenPath := filepath.Join(testRoot, test.name, "want", "wire_gen.go")
				if err := ioutil.WriteFile(testdataWireGenPath, gen.Content, 0666); err != nil {
					t.Fatalf("failed to record wire_gen.go to testdata: %v", err)
				}
			} else {
				// Replay ==> Load golden file and compare to
				// generated result. This check is meant to
				// detect non-deterministic behavior in the
				// Generate function.
				if !bytes.Equal(gen.Content, test.wantWireOutput) {
					gotS, wantS := string(gen.Content), string(test.wantWireOutput)
					diff := cmp.Diff(strings.Split(gotS, "\n"), strings.Split(wantS, "\n"))
					t.Fatalf("wire output differs from golden file. If this change is expected, run with -record to update the wire_gen.go file.\n*** got:\n%s\n\n*** want:\n%s\n\n*** diff:\n%s", gotS, wantS, diff)
				}
			}
		})
	}
}

func TestGenerateResultCommit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "wire_gen.go")

	gen := GenerateResult{OutputPath: path}
	if err := gen.Commit(); err != nil {
		t.Fatalf("Commit with empty content failed: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected no file written, got err=%v", err)
	}

	gen.Content = []byte("package p\n")
	if err := gen.Commit(); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(gen.Content) {
		t.Fatalf("Commit content mismatch, got=%q err=%v", got, err)
	}
}

func TestGenerateResultCommitWithStatus(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "wire_gen.go")
	gen := GenerateResult{
		OutputPath: path,
		Content:    []byte("package p\n"),
	}

	wrote, err := gen.CommitWithStatus()
	if err != nil {
		t.Fatalf("first CommitWithStatus failed: %v", err)
	}
	if !wrote {
		t.Fatal("expected first CommitWithStatus call to write")
	}

	wrote, err = gen.CommitWithStatus()
	if err != nil {
		t.Fatalf("second CommitWithStatus failed: %v", err)
	}
	if wrote {
		t.Fatal("expected second CommitWithStatus call to report unchanged")
	}
}

func TestGenerateRealAppArtifactParity(t *testing.T) {
	root := os.Getenv("WIRE_REAL_APP_ROOT")
	if root == "" {
		t.Skip("WIRE_REAL_APP_ROOT not set")
	}
	artifactDir := t.TempDir()
	ctx := context.Background()

	run := func(env []string) ([]GenerateResult, []string) {
		t.Helper()
		gens, errs := Generate(ctx, root, env, []string{"."}, &GenerateOptions{})
		errStrings := make([]string, len(errs))
		for i, err := range errs {
			errStrings[i] = err.Error()
		}
		sort.Strings(errStrings)
		return gens, errStrings
	}

	baseGens, baseErrs := run(os.Environ())
	artifactEnv := append(os.Environ(),
		"WIRE_LOADER_ARTIFACTS=1",
		"WIRE_LOADER_ARTIFACT_DIR="+artifactDir,
	)
	_, warmErrs := run(artifactEnv)
	if diff := cmp.Diff(baseErrs, warmErrs); diff != "" {
		t.Fatalf("artifact warm-up errors mismatch (-base +warm):\n%s", diff)
	}
	artifactGens, artifactErrs := run(artifactEnv)
	if diff := cmp.Diff(baseErrs, artifactErrs); diff != "" {
		t.Fatalf("artifact errors mismatch (-base +artifact):\n%s", diff)
	}
	if len(baseGens) != len(artifactGens) {
		t.Fatalf("generated file count = %d, want %d", len(artifactGens), len(baseGens))
	}
	for i := range baseGens {
		if baseGens[i].PkgPath != artifactGens[i].PkgPath {
			t.Fatalf("generated package[%d] = %q, want %q", i, artifactGens[i].PkgPath, baseGens[i].PkgPath)
		}
		if diff := cmp.Diff(string(baseGens[i].Content), string(artifactGens[i].Content)); diff != "" {
			t.Fatalf("generated content mismatch for %q (-base +artifact):\n%s", baseGens[i].PkgPath, diff)
		}
		baseGenErrs := comparableGenerateErrors(baseGens[i].Errs)
		artifactGenErrs := comparableGenerateErrors(artifactGens[i].Errs)
		if diff := cmp.Diff(baseGenErrs, artifactGenErrs); diff != "" {
			t.Fatalf("generate errs mismatch for %q (-base +artifact):\n%s", baseGens[i].PkgPath, diff)
		}
	}
}

func comparableGenerateErrors(errs []error) []string {
	out := make([]string, len(errs))
	for i, err := range errs {
		out[i] = err.Error()
	}
	sort.Strings(out)
	return out
}

func TestZeroValue(t *testing.T) {
	t.Parallel()

	pkg := types.NewPackage("example.com/p", "p")
	named := types.NewNamed(types.NewTypeName(token.NoPos, pkg, "S", nil), types.NewStruct(nil, nil), nil)
	ptr := types.NewPointer(named)
	array := types.NewArray(types.Typ[types.Int], 2)

	if got := zeroValue(named, nil); got != "example.com/p.S{}" {
		t.Fatalf("zeroValue struct=%q", got)
	}
	if got := zeroValue(ptr, nil); got != "nil" {
		t.Fatalf("zeroValue pointer=%q", got)
	}
	if got := zeroValue(types.Typ[types.Bool], nil); got != "false" {
		t.Fatalf("zeroValue bool=%q", got)
	}
	if got := zeroValue(types.Typ[types.Int], nil); got != "0" {
		t.Fatalf("zeroValue int=%q", got)
	}
	if got := zeroValue(types.Typ[types.String], nil); got != "\"\"" {
		t.Fatalf("zeroValue string=%q", got)
	}
	if got := zeroValue(array, nil); got != "[2]int{}" {
		t.Fatalf("zeroValue array=%q", got)
	}

	assertPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("expected panic for %s", name)
			}
		}()
		fn()
	}
	assertPanic("unsupported", func() { zeroValue(types.NewTuple(), nil) })
	assertPanic("unsafe", func() { zeroValue(types.Typ[types.UnsafePointer], nil) })
}

// TestRewritePkgRefsReservesNames protects definitions and uses when a generated import shadows a parameter.
func TestRewritePkgRefsReservesNames(t *testing.T) {
	for _, params := range []string{"time2, time", "time, time2"} {
		t.Run(params, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "wire.go", "package p; func pair("+params+" int) (int, int) { return time2, time }", 0)
			if err != nil {
				t.Fatal(err)
			}
			info := &types.Info{Defs: make(map[*ast.Ident]types.Object), Uses: make(map[*ast.Ident]types.Object)}
			pkg, err := new(types.Config).Check("example.com/p", fset, []*ast.File{file}, info)
			if err != nil {
				t.Fatal(err)
			}
			g := newGen(&packages.Package{PkgPath: pkg.Path(), Name: pkg.Name(), Types: pkg})
			g.imports["time"] = importInfo{name: "time"}
			fn := g.rewritePkgRefs(info, file.Decls[0]).(*ast.FuncDecl)
			names := fn.Type.Params.List[0].Names
			results := fn.Body.List[0].(*ast.ReturnStmt).Results
			if names[0].Name == names[1].Name || results[0].(*ast.Ident).Name != "time2" || results[1].(*ast.Ident).Name != "time3" {
				t.Fatalf("rewritten declaration: %s", types.ExprString(fn.Type))
			}
		})
	}
}

func TestGenImportHelpers(t *testing.T) {
	t.Parallel()

	pkg := &packages.Package{
		PkgPath: "example.com/p",
		Name:    "p",
		Types:   types.NewPackage("example.com/p", "p"),
	}
	pkg.Types.Scope().Insert(types.NewVar(token.NoPos, pkg.Types, "scopeVar", types.Typ[types.Int]))

	g := newGen(pkg)
	g.imports["example.com/imp"] = importInfo{name: "imp"}
	g.values[ast.NewIdent("value")] = "value"

	if !g.nameInFileScope("imp") {
		t.Fatal("expected nameInFileScope to see import name")
	}
	if !g.nameInFileScope("scopeVar") {
		t.Fatal("expected nameInFileScope to see package scope name")
	}
	if !g.nameInFileScope("value") {
		t.Fatal("expected nameInFileScope to see value name")
	}

	if got := g.qualifyImport("p", pkg.PkgPath); got != "" {
		t.Fatalf("expected local package to return empty qualifier, got=%q", got)
	}
	if got := g.qualifyImport("foo", "vendor/example.com/foo"); got == "" {
		t.Fatal("expected vendored import to be qualified")
	}
}

func goBuildCheck(goToolPath, gopath string, test *testCase) error {
	// Run `go build`.
	testExePath := filepath.Join(gopath, "bin", "testprog")
	buildCmd := []string{"build", "-o", testExePath}
	buildCmd = append(buildCmd, test.pkg)
	cmd := exec.Command(goToolPath, buildCmd...)
	cmd.Dir = filepath.Join(gopath, "src", "example.com")
	cmd.Env = append(os.Environ(), "GOPATH="+gopath)
	if buildOut, err := cmd.CombinedOutput(); err != nil {
		if len(buildOut) > 0 {
			return fmt.Errorf("build: %v; output:\n%s", err, buildOut)
		}
		return fmt.Errorf("build: %v", err)
	}

	// Run the resulting program and compare its output to the expected
	// output.
	out, err := exec.Command(testExePath).Output()
	if err != nil {
		return fmt.Errorf("run compiled program: %v", err)
	}
	if !bytes.Equal(out, test.wantProgramOutput) {
		gotS, wantS := string(out), string(test.wantProgramOutput)
		diff := cmp.Diff(strings.Split(gotS, "\n"), strings.Split(wantS, "\n"))
		return fmt.Errorf("compiled program output doesn't match:\n*** got:\n%s\n\n*** want:\n%s\n\n*** diff:\n%s", gotS, wantS, diff)
	}
	return nil
}

func TestUnexport(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"", ""},
		{"a", "a"},
		{"ab", "ab"},
		{"A", "a"},
		{"AB", "ab"},
		{"A_", "a_"},
		{"ABc", "aBc"},
		{"ABC", "abc"},
		{"AB_", "ab_"},
		{"foo", "foo"},
		{"Foo", "foo"},
		{"HTTPClient", "httpClient"},
		{"IFace", "iFace"},
		{"SNAKE_CASE", "snake_CASE"},
		{"HTTP", "http"},
	}
	for _, test := range tests {
		if got := unexport(test.name); got != test.want {
			t.Errorf("unexport(%q) = %q; want %q", test.name, got, test.want)
		}
	}
}

func TestExport(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"", ""},
		{"a", "A"},
		{"ab", "Ab"},
		{"A", "A"},
		{"AB", "AB"},
		{"A_", "A_"},
		{"ABc", "ABc"},
		{"ABC", "ABC"},
		{"AB_", "AB_"},
		{"foo", "Foo"},
		{"Foo", "Foo"},
		{"HTTPClient", "HTTPClient"},
		{"httpClient", "HttpClient"},
		{"IFace", "IFace"},
		{"iFace", "IFace"},
		{"SNAKE_CASE", "SNAKE_CASE"},
		{"HTTP", "HTTP"},
	}
	for _, test := range tests {
		if got := export(test.name); got != test.want {
			t.Errorf("export(%q) = %q; want %q", test.name, got, test.want)
		}
	}
}

func TestTypeVariableName(t *testing.T) {
	var (
		boolT           = types.Typ[types.Bool]
		stringT         = types.Typ[types.String]
		fooVarT         = types.NewNamed(types.NewTypeName(0, nil, "foo", stringT), stringT, nil)
		nonameVarT      = types.NewNamed(types.NewTypeName(0, nil, "", stringT), stringT, nil)
		barVarInFooPkgT = types.NewNamed(types.NewTypeName(0, types.NewPackage("my.example/foo", "foo"), "bar", stringT), stringT, nil)
	)
	tests := []struct {
		description     string
		typ             types.Type
		defaultName     string
		transformAppend string
		collides        map[string]bool
		want            string
	}{
		{"basic type", boolT, "", "", map[string]bool{}, "bool"},
		{"basic type with transform", boolT, "", "suffix", map[string]bool{}, "boolsuffix"},
		{"basic type with collision", boolT, "", "", map[string]bool{"bool": true}, "bool2"},
		{"basic type with transform and collision", boolT, "", "suffix", map[string]bool{"boolsuffix": true}, "boolsuffix2"},
		{"a different basic type", stringT, "", "", map[string]bool{}, "string"},
		{"named type", fooVarT, "", "", map[string]bool{}, "foo"},
		{"named type with transform", fooVarT, "", "suffix", map[string]bool{}, "foosuffix"},
		{"named type with collision", fooVarT, "", "", map[string]bool{"foo": true}, "foo2"},
		{"named type with transform and collision", fooVarT, "", "suffix", map[string]bool{"foosuffix": true}, "foosuffix2"},
		{"noname type", nonameVarT, "bar", "", map[string]bool{}, "bar"},
		{"noname type with transform", nonameVarT, "bar", "s", map[string]bool{}, "bars"},
		{"noname type with transform and collision", nonameVarT, "bar", "s", map[string]bool{"bars": true}, "bars2"},
		{"var in pkg type", barVarInFooPkgT, "", "", map[string]bool{}, "bar"},
		{"var in pkg type with collision", barVarInFooPkgT, "", "", map[string]bool{"bar": true}, "fooBar"},
		{"var in pkg type with double collision", barVarInFooPkgT, "", "", map[string]bool{"bar": true, "fooBar": true}, "bar2"},
	}
	for _, test := range tests {
		t.Run(fmt.Sprintf("%s: typeVariableName(%v, %q, %q, %v)", test.description, test.typ, test.defaultName, test.transformAppend, test.collides), func(t *testing.T) {
			got := typeVariableName(test.typ, test.defaultName, func(name string) string { return name + test.transformAppend }, func(name string) bool { return test.collides[name] })
			if !isIdent(got) {
				t.Errorf("%q is not an identifier", got)
			}
			if got != test.want {
				t.Errorf("got %q want %q", got, test.want)
			}
			if test.collides[got] {
				t.Errorf("%q collides", got)
			}
		})
	}
}

func TestDisambiguate(t *testing.T) {
	tests := []struct {
		name     string
		want     string
		collides map[string]bool
	}{
		{"foo", "foo", nil},
		{"foo", "foo2", map[string]bool{"foo": true}},
		{"foo", "foo3", map[string]bool{"foo": true, "foo1": true, "foo2": true}},
		{"foo1", "foo1_2", map[string]bool{"foo": true, "foo1": true, "foo2": true}},
		{"foo\u0661", "foo\u0661", map[string]bool{"foo": true, "foo1": true, "foo2": true}},
		{"foo\u0661", "foo\u06612", map[string]bool{"foo": true, "foo1": true, "foo2": true, "foo\u0661": true}},
		{"select", "select2", nil},
		{"var", "var2", nil},
	}
	for _, test := range tests {
		t.Run(fmt.Sprintf("disambiguate(%q, %v)", test.name, test.collides), func(t *testing.T) {
			got := disambiguate(test.name, func(name string) bool { return test.collides[name] })
			if !isIdent(got) {
				t.Errorf("%q is not an identifier", got)
			}
			if got != test.want {
				t.Errorf("got %q want %q", got, test.want)
			}
			if test.collides[got] {
				t.Errorf("%q collides", got)
			}
		})
	}
}

func isIdent(s string) bool {
	if len(s) == 0 {
		return false
	}
	r, i := utf8.DecodeRuneInString(s)
	if !unicode.IsLetter(r) && r != '_' {
		return false
	}
	for i < len(s) {
		r, sz := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return false
		}
		i += sz
	}
	return true
}

// scrubError rewrites the given string to remove occurrences of GOPATH/src,
// rewrites OS-specific path separators to slashes, and any line/column
// information to a fixed ":x:y". For example, if the gopath parameter is
// "C:\GOPATH" and running on Windows, the string
// "C:\GOPATH\src\foo\bar.go:15:4" would be rewritten to "foo/bar.go:x:y".
func scrubError(gopath string, s string) string {
	s = normalizeLegacyUnexportedName(normalizeHeaderRelativeError(s))
	sb := new(strings.Builder)
	query := gopath + string(os.PathSeparator) + "src" + string(os.PathSeparator)
	for {
		// Find next occurrence of source root. This indicates the next path to
		// scrub.
		start := strings.Index(s, query)
		if start == -1 {
			sb.WriteString(s)
			break
		}

		// Find end of file name (extension ".go").
		fileStart := start + len(query)
		fileEnd := strings.Index(s[fileStart:], ".go")
		if fileEnd == -1 {
			// If no ".go" occurs to end of string, further searches will fail too.
			// Break the loop.
			sb.WriteString(s)
			break
		}
		fileEnd += fileStart + 3 // Advance to end of extension.

		// Write out file name and advance scrub position.
		file := s[fileStart:fileEnd]
		if os.PathSeparator != '/' {
			file = strings.Replace(file, string(os.PathSeparator), "/", -1)
		}
		sb.WriteString(s[:start])
		sb.WriteString(file)
		s = s[fileEnd:]

		// Peek past to see if there is line/column info.
		linecol, linecolLen := scrubLineColumn(s)
		sb.WriteString(linecol)
		s = s[linecolLen:]
	}
	return strings.TrimRight(sb.String(), "\n")
}

// normalizeLegacyUnexportedName aligns the Go 1.19 compiler diagnostic with newer Go releases.
func normalizeLegacyUnexportedName(s string) string {
	const marker = ": "
	const suffix = " not exported by package "
	idx := strings.Index(s, marker)
	if idx == -1 {
		return s
	}
	rest := s[idx+len(marker):]
	end := strings.Index(rest, suffix)
	if end == -1 {
		return s
	}
	name := rest[:end]
	if !isLowerIdent(name) {
		return s
	}
	return s[:idx] + ": name " + rest
}

func normalizeHeaderRelativeError(s string) string {
	const headerPrefix = "-: # "
	if !strings.HasPrefix(s, headerPrefix) {
		return s
	}
	pkgAndRest := strings.TrimPrefix(s, headerPrefix)
	newline := strings.IndexByte(pkgAndRest, '\n')
	if newline == -1 {
		return s
	}
	pkg := strings.TrimSpace(pkgAndRest[:newline])
	rest := strings.TrimLeft(pkgAndRest[newline+1:], "\n")
	if pkg == "" || rest == "" {
		return s
	}

	firstLineEnd := strings.IndexByte(rest, '\n')
	if firstLineEnd == -1 {
		firstLineEnd = len(rest)
	}
	firstLine := rest[:firstLineEnd]
	rewritten, ok := canonicalizeRelativeErrorPath(pkg, firstLine)
	if !ok {
		return s
	}
	return normalizeLegacyUndefinedQualifiedName(rewritten + rest[firstLineEnd:])
}

func canonicalizeRelativeErrorPath(pkg, line string) (string, bool) {
	goExt := strings.Index(line, ".go")
	if goExt == -1 {
		return "", false
	}
	goExt += len(".go")
	linecol, n := scrubLineColumn(line[goExt:])
	if n == 0 {
		return "", false
	}
	file := line[:goExt]
	suffix := line[goExt+n:]
	file = strings.ReplaceAll(file, "\\", "/")
	file = strings.TrimPrefix(file, "./")
	file = strings.TrimPrefix(file, "/")
	baseDir := path.Base(pkg)
	if strings.HasPrefix(file, pkg+"/") {
		return file + linecol + suffix, true
	}
	if strings.HasPrefix(file, baseDir+"/") {
		file = pkg + "/" + strings.TrimPrefix(file, baseDir+"/")
		return file + linecol + suffix, true
	}
	if !strings.Contains(file, "/") {
		return pkg + "/" + file + linecol + suffix, true
	}
	return "", false
}

func normalizeLegacyUndefinedQualifiedName(s string) string {
	const marker = ": undefined: "
	idx := strings.Index(s, marker)
	if idx == -1 {
		return s
	}
	qualified := s[idx+len(marker):]
	end := len(qualified)
	for i, r := range qualified {
		if r == '\n' || r == '\r' || r == '\t' || r == ' ' {
			end = i
			break
		}
	}
	qualified = qualified[:end]
	dot := strings.IndexByte(qualified, '.')
	if dot == -1 || dot == 0 || dot == len(qualified)-1 {
		return s
	}
	pkgName := qualified[:dot]
	name := qualified[dot+1:]
	if name == "" || !isLowerIdent(name) {
		return s
	}
	return s[:idx] + ": name " + name + " not exported by package " + pkgName
}

func isLowerIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 && !unicode.IsLower(r) {
			return false
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return false
		}
	}
	return true
}

func scrubLineColumn(s string) (replacement string, n int) {
	if !strings.HasPrefix(s, ":") {
		return "", 0
	}
	// Skip first colon and run of digits.
	for n++; len(s) > n && '0' <= s[n] && s[n] <= '9'; {
		n++
	}
	if n == 1 {
		// No digits followed colon.
		return "", 0
	}

	// Start on column part.
	if !strings.HasPrefix(s[n:], ":") {
		return ":x", n
	}
	lineEnd := n
	// Skip second colon and run of digits.
	for n++; len(s) > n && '0' <= s[n] && s[n] <= '9'; {
		n++
	}
	if n == lineEnd+1 {
		// No digits followed second colon.
		return ":x", lineEnd
	}
	return ":x:y", n
}

func filterLegacyCompilerErrors(errs []string) []string {
	hasCanonicalPath := false
	for _, err := range errs {
		if strings.HasPrefix(err, "example.com/") {
			hasCanonicalPath = true
			break
		}
	}
	if !hasCanonicalPath {
		return errs
	}

	filtered := errs[:0]
	for _, err := range errs {
		if strings.HasPrefix(err, "-: # ") {
			continue
		}
		filtered = append(filtered, err)
	}
	return filtered
}

func TestScrubErrorCanonicalizesHeaderRelativePath(t *testing.T) {
	const gopath = "/tmp/wire_test"
	got := scrubError(gopath, "-: # example.com/foo\nfoo/wire.go:26:33: not enough arguments in call to wire.InterfaceValue")
	want := "example.com/foo/wire.go:x:y: not enough arguments in call to wire.InterfaceValue"
	if got != want {
		t.Fatalf("scrubError() = %q, want %q", got, want)
	}
}

func TestScrubErrorCanonicalizesHeaderRootRelativePath(t *testing.T) {
	const gopath = "/tmp/wire_test"
	got := scrubError(gopath, "-: # example.com/foo\n/wire.go:27:17: name foo not exported by package bar")
	want := "example.com/foo/wire.go:x:y: name foo not exported by package bar"
	if got != want {
		t.Fatalf("scrubError() = %q, want %q", got, want)
	}
}

type testCase struct {
	name                 string
	pkg                  string
	header               []byte
	goFiles              map[string][]byte
	wantProgramOutput    []byte
	wantWireOutput       []byte
	wantWireError        bool
	wantWireErrorStrings []string
}

// loadTestCase reads a test case from a directory.
//
// The directory structure is:
//
//	root/
//
//		pkg
//			file containing the package name containing the inject function
//			(must also be package main)
//
//		...
//			any Go files found recursively placed under GOPATH/src/...
//
//		want/
//
//			wire_errs.txt
//					Expected errors from the Wire Generate function,
//					missing if no errors expected.
//					Distinct errors are separated by a blank line,
//					and line numbers and line positions are scrubbed
//					(e.g. "$GOPATH/src/foo.go:52:8" --> "foo.go:x:y").
//
//			wire_gen.go
//					verified output of wire from a test run with
//					-record, missing if wire_errs.txt is present
//
//			program_out.txt
//					expected output from the final compiled program,
//					missing if wire_errs.txt is present
func loadTestCase(root string, wireGoSrc []byte) (*testCase, error) {
	name := filepath.Base(root)
	pkg, err := ioutil.ReadFile(filepath.Join(root, "pkg"))
	if err != nil {
		return nil, fmt.Errorf("load test case %s: %v", name, err)
	}
	header, _ := ioutil.ReadFile(filepath.Join(root, "header"))
	var wantProgramOutput []byte
	var wantWireOutput []byte
	wireErrb, err := ioutil.ReadFile(filepath.Join(root, "want", "wire_errs.txt"))
	wantWireError := err == nil
	var wantWireErrorStrings []string
	if wantWireError {
		for _, errs := range strings.Split(string(wireErrb), "\n\n") {
			// Allow for trailing newlines, which can be hard to remove in some editors.
			wantWireErrorStrings = append(wantWireErrorStrings, strings.TrimRight(errs, "\n\r"))
		}
	} else {
		if !*record {
			wantWireOutput, err = ioutil.ReadFile(filepath.Join(root, "want", "wire_gen.go"))
			if err != nil {
				return nil, fmt.Errorf("load test case %s: %v, if this is a new testcase, run with -record to generate the wire_gen.go file", name, err)
			}
		}
		wantProgramOutput, err = ioutil.ReadFile(filepath.Join(root, "want", "program_out.txt"))
		if err != nil {
			return nil, fmt.Errorf("load test case %s: %v", name, err)
		}
	}
	goFiles := map[string][]byte{
		"github.com/goforj/wire/wire.go": wireGoSrc,
	}
	err = filepath.Walk(root, func(src string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, src)
		if err != nil {
			return err // unlikely
		}
		if info.Mode().IsDir() && rel == "want" {
			// The "want" directory should not be included in goFiles.
			return filepath.SkipDir
		}
		if !info.Mode().IsRegular() || filepath.Ext(src) != ".go" {
			return nil
		}
		data, err := ioutil.ReadFile(src)
		if err != nil {
			return err
		}
		goFiles["example.com/"+filepath.ToSlash(rel)] = data
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("load test case %s: %v", name, err)
	}
	return &testCase{
		name:                 name,
		pkg:                  string(bytes.TrimSpace(pkg)),
		header:               header,
		goFiles:              goFiles,
		wantWireOutput:       wantWireOutput,
		wantProgramOutput:    wantProgramOutput,
		wantWireError:        wantWireError,
		wantWireErrorStrings: wantWireErrorStrings,
	}, nil
}

// materialize creates a new GOPATH at the given directory, which may or
// may not exist.
func (test *testCase) materialize(gopath string) error {
	for name, content := range test.goFiles {
		dst := filepath.Join(gopath, "src", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0777); err != nil {
			return fmt.Errorf("materialize GOPATH: %v", err)
		}
		if err := ioutil.WriteFile(dst, content, 0666); err != nil {
			return fmt.Errorf("materialize GOPATH: %v", err)
		}
	}

	// Add go.mod files to example.com and github.com/goforj/wire.
	const importPath = "example.com"
	const depPath = "github.com/goforj/wire"
	depLoc := filepath.Join(gopath, "src", filepath.FromSlash(depPath))
	example := fmt.Sprintf("module %s\n\ngo 1.18\n\nrequire %s v0.1.0\nreplace %s => %s\n", importPath, depPath, depPath, depLoc)
	gomod := filepath.Join(gopath, "src", filepath.FromSlash(importPath), "go.mod")
	if err := ioutil.WriteFile(gomod, []byte(example), 0666); err != nil {
		return fmt.Errorf("generate go.mod for %s: %v", gomod, err)
	}
	if err := ioutil.WriteFile(filepath.Join(depLoc, "go.mod"), []byte("module "+depPath+"\n"), 0666); err != nil {
		return fmt.Errorf("generate go.mod for %s: %v", depPath, err)
	}
	return nil
}
