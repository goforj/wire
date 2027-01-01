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
	"errors"
	"go/scanner"
	"go/types"
	"go/version"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

// TestDependencyReleaseTag keeps Go's file selection authoritative without
// allowing a tag that even the active toolchain cannot satisfy.
func TestDependencyReleaseTag(t *testing.T) {
	for _, active := range []string{"go1.98", "go1.99"} {
		l := sourceFixture(t)
		l.activeGo = func() projectGo { return projectGo{GOVERSION: active} }
		l.meta["example.org/dep"].Module = &goListModule{GoVersion: "1.20"}
		path := l.meta["example.org/dep"].GoFiles[0]
		writeTestFile(t, path, `//go:build go1.99

package dep
import "example.org/dep/model"
const Size = max(1, 2)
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

// TestModuleLanguage checks an external provider with a lower language
// version than the application, including the implicit version of old modules.
func TestModuleLanguage(t *testing.T) {
	for _, tc := range []struct {
		lang string
		fail bool
	}{
		{"", true},
		{"1.20", true},
		{"1.21.0", false},
		{"1.99", false},
	} {
		l := sourceFixture(t)
		dep := l.meta["example.org/dep"]
		dep.Module = &goListModule{GoVersion: tc.lang}
		writeTestFile(t, dep.GoFiles[0], `package dep
import "example.org/dep/model"
const Size = max(1, 2)
func New() model.Value { return model.Value{} }
`)
		err := l.checkSourceGraph()
		if tc.fail {
			if err == nil || !strings.Contains(err.Error(), "requires go1.21") {
				t.Errorf("go %q: expected a language error, got %v", tc.lang, err)
			}
		} else if err != nil {
			t.Errorf("go %q: %v", tc.lang, err)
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

// TestRebuildHintSelection checks that an error only starts Go when the
// validated selection cannot confirm which toolchain chose the files.
func TestRebuildHintSelection(t *testing.T) {
	r := moduleRequest(t, ".")
	writeTestFile(t, filepath.Join(r.WD, "app.go"), "package app\n")
	r.Env = append(r.Env, "WIRE_CACHE_DIR="+t.TempDir())
	r.sourceOnly = true
	for _, flags := range []string{"", "-trimpath"} {
		r.Env = append(r.Env, "GOFLAGS="+flags)
		// The module scan verifies the Go version. With -trimpath, Go selects the files.
		wantQuery := flags != ""
		for _, repeat := range []bool{false, true} {
			cache, err := discover[string](t.Context(), r, "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			if cache.reused != repeat {
				t.Fatalf("flags %q, repeat %v: reused %v", flags, repeat, cache.reused)
			}
			queried := false
			activeGo := func() projectGo {
				queried = true
				return projectGo{GOVERSION: runtime.Version()}
			}
			if hint := rebuildHint(cache.Discovery(), activeGo); hint != "" || queried != wantQuery {
				t.Fatalf("flags %q, repeat %v: queried %v, hint %q", flags, repeat, queried, hint)
			}
			if err := cache.Store(nil); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestRebuildHint avoids blaming toolchain selection for ordinary type errors
// when the project uses an older, identical or unknown Go language version.
func TestRebuildHint(t *testing.T) {
	query := projectToolchain(t.Context(), PackageLoadRequest{WD: filepath.Join(t.TempDir(), "missing")})
	if got := rebuildHint(nil, query); got != "" {
		t.Errorf("unexpected guidance after failed Go query: %s", got)
	}
	for _, active := range []string{"", "go1.24.0", runtime.Version(), version.Lang(runtime.Version()) + ".999"} {
		activeGo := func() projectGo { return projectGo{GOVERSION: active} }
		if got := rebuildHint(nil, activeGo); got != "" {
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
	for _, flags := range []string{"-trimpath -mod=vendor", "-modfile=local.mod"} {
		project := projectGo{GOVERSION: "go1.27.5", GOFLAGS: flags}
		if msg := project.rebuildMessage("go1.25.1", info); !strings.Contains(msg, "GOFLAGS=-mod=readonly") {
			t.Errorf("install would inherit %q: %s", flags, msg)
		}
	}
	gopath := projectGo{GOVERSION: "go1.27.5", GO111MODULE: "off"}
	if msg := gopath.rebuildMessage("go1.25.1", info); !strings.Contains(msg, "GO111MODULE=on") {
		t.Errorf("versioned install needs module mode: %s", msg)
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
	info.Deps = []*debug.Module{{Path: "example.org/lib", Replace: &debug.Module{Path: "../lib"}}}
	if msg := active.rebuildMessage("go1.25.1", info); strings.Contains(msg, "go install") {
		t.Errorf("upstream command would discard a dependency replacement: %s", msg)
	}
	info.Deps = nil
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

// TestGeneratorVersionFallback requires a binary fingerprint for builds without a reliable version.
func TestGeneratorVersionFallback(t *testing.T) {
	if GeneratorVersion(nil) != "" {
		t.Fatal("missing build info should use the executable")
	}
	for _, version := range []string{"", "(devel)", "v1.4.0+dirty"} {
		if GeneratorVersion(&debug.BuildInfo{Main: debug.Module{Version: version}}) != "" {
			t.Fatalf("version %q should use the executable", version)
		}
	}
}
