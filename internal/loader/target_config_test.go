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
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestTypeGoVersionForMeta(t *testing.T) {
	tests := []struct {
		name string
		meta *packageMeta
		want string
	}{
		{name: "nil", meta: nil, want: ""},
		{name: "no module", meta: &packageMeta{}, want: ""},
		{name: "empty version", meta: &packageMeta{Module: &goListModule{}}, want: ""},
		{name: "module version", meta: &packageMeta{Module: &goListModule{GoVersion: "1.25.0"}}, want: "go1.25.0"},
		{name: "already prefixed", meta: &packageMeta{Module: &goListModule{GoVersion: "go1.22"}}, want: "go1.22"},
		{name: "future checker version", meta: &packageMeta{Module: &goListModule{GoVersion: "1.99.0"}}, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := typeGoVersionForMeta(test.meta); got != test.want {
				t.Fatalf("typeGoVersionForMeta() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestTypeGoVersionForChecker(t *testing.T) {
	for _, test := range []struct {
		name           string
		moduleVersion  string
		checkerVersion string
		want           string
	}{
		{name: "newer than checker", moduleVersion: "1.27.0", checkerVersion: "go1.25.0", want: ""},
		{name: "newer patch than checker", moduleVersion: "1.25.1", checkerVersion: "go1.25.0", want: ""},
		{name: "equal to checker", moduleVersion: "1.25.0", checkerVersion: "go1.25.0", want: "go1.25.0"},
		{name: "older than checker", moduleVersion: "1.21.0", checkerVersion: "go1.25.0", want: "go1.21.0"},
		{name: "unknown checker", moduleVersion: "1.25.0", checkerVersion: "", want: "go1.25.0"},
		{name: "invalid module version", moduleVersion: "not-a-version", checkerVersion: "go1.25.0", want: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			meta := &packageMeta{Module: &goListModule{GoVersion: test.moduleVersion}}
			if got := typeGoVersionForChecker(meta, test.checkerVersion); got != test.want {
				t.Fatalf("typeGoVersionForChecker() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestTypeSizesForEnv(t *testing.T) {
	for _, test := range []struct {
		arch string
		want int64
	}{
		{arch: "386", want: 4},
		{arch: "amd64", want: 8},
	} {
		t.Run(test.arch, func(t *testing.T) {
			sizes := typeSizesForEnv([]string{"GOARCH=" + test.arch})
			if sizes == nil {
				t.Fatalf("typeSizesForEnv(GOARCH=%s) = nil", test.arch)
			}
			if got := sizes.Sizeof(types.Typ[types.Int]); got != test.want {
				t.Fatalf("int size for %s = %d, want %d", test.arch, got, test.want)
			}
		})
	}
}

func TestLoadPackagesCustomHonorsTargetGOARCH(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/archtest\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(root, "arch", "arch.go"), strings.Join([]string{
		"package arch",
		"",
		"var A [1 << 40]byte",
		"",
		"func Use() int { return len(A) }",
		"",
	}, "\n"))

	for _, test := range []struct {
		arch    string
		wantErr bool
	}{
		{arch: "amd64"},
		{arch: "386", wantErr: true},
	} {
		t.Run(test.arch, func(t *testing.T) {
			env := append(os.Environ(),
				// linux supports both amd64 and 386 on every CI host.
				"GOOS=linux",
				"GOARCH="+test.arch,
				"GOWORK=off",
				"WIRE_CACHE_DIR="+tempCacheDirForTest(t, "wire-arch-cache-"),
				"WIRE_LOADER_ARTIFACTS=0",
			)
			result := loadPackagesForTest(t, root, env, []string{"./arch"}, ModeCustom)
			pkg := collectGraph(result.Packages)["example.com/archtest/arch"]
			if pkg == nil {
				t.Fatal("arch package not loaded")
			}
			errText := packageErrorsText(pkg)
			if test.wantErr {
				if !strings.Contains(errText, "invalid array length") {
					t.Fatalf("GOARCH=%s errors = %q, want invalid array length", test.arch, errText)
				}
			} else if errText != "" {
				t.Fatalf("GOARCH=%s unexpected errors: %s", test.arch, errText)
			}
		})
	}
}

func TestLoadPackagesCustomHonorsModuleGoVersion(t *testing.T) {
	source := strings.Join([]string{
		"package versioned",
		"",
		"func Count() int {",
		"\tn := 0",
		"\tfor range 3 {",
		"\t\tn++",
		"\t}",
		"\treturn n",
		"}",
		"",
	}, "\n")

	for _, test := range []struct {
		name       string
		goVersion  string
		wantErrMsg string
	}{
		{name: "old language version", goVersion: "1.21.0", wantErrMsg: "requires go1.22 or later"},
		{name: "new language version", goVersion: "1.22.0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runModuleGoVersionCase(t, source, test.goVersion, test.wantErrMsg)
		})
	}
}

// TestLoadCustomPackagesAllowsFutureModuleGoVersion simulates a mixed-toolchain
// setup where the project declares a Go version newer than the embedded checker.
func TestLoadCustomPackagesAllowsFutureModuleGoVersion(t *testing.T) {
	root := t.TempDir()
	sourcePath := filepath.Join(root, "future.go")
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/future\n\ngo 1.25.0\n")
	writeTestFile(t, sourcePath, "package future\n\nfunc Provide() int { return 42 }\n")
	meta := map[string]*packageMeta{
		"example.com/future": {
			ImportPath: "example.com/future",
			Name:       "future",
			Dir:        root,
			GoFiles:    []string{sourcePath},
			Module: &goListModule{
				Path:      "example.com/future",
				Main:      true,
				Dir:       root,
				GoMod:     filepath.Join(root, "go.mod"),
				GoVersion: "1.99.0",
			},
		},
	}
	env := append(os.Environ(),
		"GOOS=linux",
		"GOARCH=amd64",
		"GOWORK=off",
		"WIRE_CACHE_DIR="+tempCacheDirForTest(t, "wire-future-cache-"),
		"WIRE_LOADER_ARTIFACTS=0",
	)
	roots, err := loadCustomPackagesFromMeta(
		context.Background(),
		root,
		env,
		token.NewFileSet(),
		meta,
		map[string]struct{}{"example.com/future": {}},
		[]string{"example.com/future"},
		nil,
		0,
		"test",
	)
	if err != nil {
		t.Fatalf("loadCustomPackagesFromMeta: %v", err)
	}
	if len(roots) != 1 {
		t.Fatalf("loaded %d roots, want 1", len(roots))
	}
	if errText := packageErrorsText(roots[0]); errText != "" {
		t.Fatalf("future module errors = %q, want none", errText)
	}
}

func TestEffectiveTargetFromGOENV(t *testing.T) {
	goenv := filepath.Join(t.TempDir(), "goenv")
	writeTestFile(t, goenv, "GOARCH=386\n")
	env := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GOARCH", "GOOS", "GOENV":
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "GOOS=linux", "GOENV="+goenv)
	target := EffectiveTarget(context.Background(), t.TempDir(), env)
	if target.GOOS != "linux" || target.GOARCH != "386" {
		t.Fatalf("EffectiveTarget() = %+v, want GOOS=linux GOARCH=386", target)
	}
}

func runModuleGoVersionCase(t *testing.T, source, goVersion, wantErrMsg string) {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module example.com/versiontest\n\ngo "+goVersion+"\n")
	writeTestFile(t, filepath.Join(root, "versioned", "versioned.go"), source)
	env := append(os.Environ(),
		"GOWORK=off",
		"WIRE_CACHE_DIR="+tempCacheDirForTest(t, "wire-version-cache-"),
		"WIRE_LOADER_ARTIFACTS=0",
	)
	result := loadPackagesForTest(t, root, env, []string{"./versioned"}, ModeCustom)
	pkg := collectGraph(result.Packages)["example.com/versiontest/versioned"]
	if pkg == nil {
		t.Fatal("versioned package not loaded")
	}
	errText := packageErrorsText(pkg)
	if wantErrMsg != "" {
		if !strings.Contains(errText, wantErrMsg) {
			t.Fatalf("go %s errors = %q, want %q", goVersion, errText, wantErrMsg)
		}
	} else if errText != "" {
		t.Fatalf("go %s unexpected errors: %s", goVersion, errText)
	}
}

func packageErrorsText(pkg *packages.Package) string {
	var b strings.Builder
	for _, err := range pkg.Errors {
		b.WriteString(err.Error())
		b.WriteByte('\n')
	}
	return b.String()
}
