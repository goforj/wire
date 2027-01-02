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
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goforj/wire/internal/cachepolicy"
)

// TestOverlayFlags keeps ordinary flag values distinct from actual Go overlays.
func TestOverlayFlags(t *testing.T) {
	for _, tc := range []struct {
		flags string
		want  bool
	}{
		{"", false},
		{"-overlay=files.json", true},
		{"-trimpath\t--overlay=files.json\n", true},
		{`"-overlay=a file.json" -race`, true},
		{`'-ldflags=-X main.name=-overlay=ignored' -modfile=test-overlay.mod`, false},
		{`'-trimpath''--overlay=files.json'`, true},
		{"-overlay=a.json -overlay=", false},
		{"-overlay= -overlay=b.json", true},
	} {
		if got := hasOverlay(tc.flags); got != tc.want {
			t.Errorf("GOFLAGS=%q: hasOverlay = %v, want %v", tc.flags, got, tc.want)
		}
	}
}

// TestRequestConfig tracks workspace discovery above the module and local
// replacements whose module files are outside the working directory.
func TestRequestConfig(t *testing.T) {
	base := canonicalLoaderPath(t.TempDir())
	app := filepath.Join(base, "app")
	lib := filepath.Join(base, "lib")
	goenv := filepath.Join(base, "goenv")
	sdk := filepath.Join(base, "sdk")
	req := goListRequest{WD: app, Env: []string{"GOENV=" + goenv, "GOROOT=" + sdk}}
	writeTestFile(t, filepath.Join(app, "go.mod"), "module app\nreplace a.example/mod => ../local\nreplace b.example/mod => b.example/mod v1.0.0\n")
	writeTestFile(t, filepath.Join(lib, "go.mod"), "module lib\n")
	writeTestFile(t, goenv, "GOOS=linux\n")
	if err := os.MkdirAll(filepath.Join(lib, "child", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	snapshot := func() discoveryInputs {
		t.Helper()
		in := discoveryInputs{Dirs: []discoveryDirMeta{{Path: filepath.Join(lib, "child", "pkg")}}}
		if !in.captureConfig(req, map[string]bool{app: true, lib: true}) || in.validate() != unchanged {
			t.Fatal("stable build inputs failed validation")
		}
		return in
	}
	in := snapshot()
	writeTestFile(t, filepath.Join(base, "local", "go.sum"), "unrelated\n")
	if in.validate() != unchanged {
		t.Fatal("a replacement module's unused go.sum invalidated the request")
	}
	for _, change := range []struct{ name, content string }{
		{filepath.Join(base, "local", "go.mod"), "module a.example/mod\nrequire x.example/lib v1.0.0\n"},
		{filepath.Join(base, "local", "go.mod"), "module a.example/mod\nrequire x.example/lib v1.1.0\n"},
		{filepath.Join(base, "go.work"), "go 1.25\nuse (\n./app\n./other\n)\nreplace c.example/mod => ./third\n"},
		{filepath.Join(base, "third", "go.mod"), "module c.example/mod\n"},
		{filepath.Join(base, "other", "go.mod"), "module other\nreplace d.example/mod => ../fourth\n"},
		{filepath.Join(base, "fourth", "go.mod"), "module d.example/mod\n"},
		{filepath.Join(base, "vendor", "modules.txt"), "# replaced\n"},
		{filepath.Join(lib, "go.mod"), "module other\n"},
		{filepath.Join(lib, "child", "go.mod"), "module split\n"},
		{filepath.Join(app, "vendor", "modules.txt"), "# lib\n"},
		{goenv, "GOOS=windows\n"},
		{filepath.Join(sdk, "go.env"), "GOTOOLCHAIN=go1.25.1\n"},
		{filepath.Join(sdk, "go.env"), "GOTOOLCHAIN=go1.27.0\n"},
	} {
		in := snapshot()
		writeTestFile(t, change.name, change.content)
		if in.validate() != rediscover {
			t.Errorf("missed change to %s", change.name)
		}
	}
	writeTestFile(t, filepath.Join(base, "other", "go.mod"), "replace invalid\n")
	if new(discoveryInputs).captureConfig(req, nil) {
		t.Fatal("cached an invalid workspace member replacement")
	}
	writeTestFile(t, filepath.Join(base, "go.work"), "bad directive\n")
	if new(discoveryInputs).captureConfig(req, nil) {
		t.Fatal("cached an unsupported workspace")
	}
	req.Env = append(req.Env, "GOWORK=off")
	for _, setting := range []string{"GOWORK=/other/go.work", "GOFLAGS=-overlay=elsewhere"} {
		writeTestFile(t, goenv, setting+"\n")
		var in discoveryInputs
		if in.captureConfig(req, nil) {
			t.Errorf("cached indirect configuration %s", setting)
		}
	}
	writeTestFile(t, goenv, "")
	writeTestFile(t, filepath.Join(app, "go.mod"), "replace invalid\n")
	if new(discoveryInputs).captureConfig(req, nil) {
		t.Fatal("cached an invalid main module replacement")
	}
}

// TestWorkspaceLinks uses two logical paths to one checkout. Go walks
// upward from a matching PWD, so each link can select a different provider.
func TestWorkspaceLinks(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		t.Skip("Go does not use PWD on this platform")
	}
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	req.Env = append(req.Env, "GOWORK=auto", "GOPROXY=off", "WIRE_CACHE_DIR="+t.TempDir())
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib\"\n")
	workspace := func() string {
		t.Helper()
		dir := canonicalLoaderPath(t.TempDir())
		if err := os.Symlink(req.WD, filepath.Join(dir, "app")); err != nil {
			t.Skip(err)
		}
		writeTestFile(t, filepath.Join(dir, "go.work"), "go 1.25.0\nuse (\n./app\n./lib\n)\n")
		writeTestFile(t, filepath.Join(dir, "lib", "go.mod"), "module example.org/lib\ngo 1.25.0\n")
		writeTestFile(t, filepath.Join(dir, "lib", "lib.go"), "package lib\n")
		return dir
	}
	a, b := workspace(), workspace()
	for _, enter := range []struct {
		dir string
		hit bool
	}{{a, false}, {a, true}, {b, false}, {b, true}, {a, true}} {
		r := req
		link := filepath.Join(enter.dir, "app")
		r.Env = append(req.Env, "PWD="+link)
		if !enter.hit {
			r.WD = link
		}
		c, err := discover[string](t.Context(), r, "test", nil)
		if err != nil {
			t.Fatal(err)
		}
		m := c.snapshot.meta["example.org/lib"]
		if c.reused != enter.hit || m == nil || m.Dir != filepath.Join(enter.dir, "lib") {
			t.Fatalf("workspace %s: hit=%t, want %t, dependency %+v", enter.dir, c.reused, enter.hit, m)
		}
		if err := c.Store(nil); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GOWORK", "auto")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("WIRE_CACHE_DIR", t.TempDir())
	req.WD, req.Env = filepath.Join(b, "app"), nil
	for _, fresh := range []bool{false, true} {
		req.Fresh = fresh
		meta, err := runGoList(t.Context(), req)
		m := meta["example.org/lib"]
		if err != nil || m == nil || m.Dir != filepath.Join(b, "lib") {
			t.Fatalf("implicit environment, fresh=%t: dependency %+v, err %v", fresh, m, err)
		}
	}
}

// TestWorkspaceCreatedAboveLink protects the first run after a workspace
// appears outside the physical checkout, without any local source edit.
func TestWorkspaceCreatedAboveLink(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		t.Skip("Go does not use PWD on this platform")
	}
	req := moduleRequest(t, ".")
	root := canonicalLoaderPath(t.TempDir())
	link := filepath.Join(root, "app")
	if err := os.Symlink(req.WD, link); err != nil {
		t.Skip(err)
	}
	// A subprocess can inherit PWD from a different working directory.
	for _, pwd := range []string{root, filepath.Join(root, "missing")} {
		r := req
		r.Env = append(req.Env, "PWD="+pwd)
		if got := r.workspaceDir(); got != req.WD {
			t.Fatalf("unrelated PWD selected %q instead of %q", got, req.WD)
		}
	}
	req.Env = append(req.Env, "GOWORK=auto", "PWD="+link)
	var in discoveryInputs
	if !in.captureConfig(req, map[string]bool{req.WD: true}) || in.validate() != unchanged {
		t.Fatal("cannot capture initial module")
	}
	writeTestFile(t, filepath.Join(root, "go.work"), "go 1.25.0\nuse ./app\n")
	if in.validate() != rediscover {
		t.Fatal("missed a new workspace above the link")
	}
}

// TestLauncherWorkspace covers a workspace selected outside the caller's
// environment. Changes to its unused members can alter dependency versions.
func TestLauncherWorkspace(t *testing.T) {
	req := moduleRequest(t, ".")
	root := t.TempDir()
	req.active.GOWORK = filepath.Join(root, "go.work")
	writeTestFile(t, req.active.GOWORK, "go 1.25\nuse ./other\n")
	manifest := filepath.Join(root, "other", "go.mod")
	writeTestFile(t, manifest, "module example.org/other\n")
	var in discoveryInputs
	if !in.captureConfig(req, map[string]bool{req.WD: true}) || in.validate() != unchanged {
		t.Fatal("failed to capture the active workspace")
	}
	writeTestFile(t, manifest, "module example.org/other\nrequire example.org/lib v1.1.0\n")
	if in.validate() != rediscover {
		t.Fatal("missed a version change in the launcher's workspace")
	}
}

// TestToolchainDefaults checks precedence and relative roots against the
// project directory, which can differ from Wire's working directory.
func TestToolchainDefaults(t *testing.T) {
	req := moduleRequest(t, ".")
	sdk := t.TempDir()
	req.toolRoots = []string{sdk}
	saved := t.TempDir()
	goenv := filepath.Join(t.TempDir(), "env")
	for _, tc := range []struct{ root, saved, want string }{
		{"", "", sdk},
		{sdk, saved, saved},
		{"../local", "", filepath.Join(req.WD, "../local")},
		{"", "tools/go", filepath.Join(req.WD, "tools/go")},
	} {
		writeTestFile(t, goenv, "GOROOT="+tc.saved+"\n")
		req.Env = append(req.Env, "GOROOT="+tc.root, "GOENV="+goenv)
		checkSDKChange(t, req, tc.want)
	}
	bad := t.TempDir()
	if err := os.Mkdir(filepath.Join(bad, "go.env"), 0755); err != nil {
		t.Fatal(err)
	}
	req.Env = []string{"GOENV=off", "GOROOT=" + bad}
	if new(discoveryInputs).captureTarget(req) {
		t.Fatal("cached an unreadable SDK configuration")
	}
}

// TestLinkedProjectDefaults checks that ../ in GOROOT follows the working
// directory of the Go process even when PWD names a link to that directory.
func TestLinkedProjectDefaults(t *testing.T) {
	req := moduleRequest(t, ".")
	root := filepath.Join(filepath.Dir(req.WD), "sdk")
	link := filepath.Join(t.TempDir(), "project")
	if err := os.Symlink(req.WD, link); err != nil {
		t.Skip(err)
	}
	req.WD = link
	req.Env = append(req.Env, "GOROOT=../sdk")
	checkSDKChange(t, req, root)
}

// TestRelativeGoRoot checks that standard library files resolve from the
// project directory even when Wire runs from another directory.
func TestRelativeGoRoot(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	active, err := queryGoEnv(t.Context(), req, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(active.GOROOT, filepath.Join(req.WD, "sdk")); err != nil {
		t.Skip(err)
	}
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"time\"\n")
	req.Env = append(req.Env, "GOROOT=sdk", "WIRE_CACHE_DIR="+t.TempDir())
	want := filepath.Join(canonicalLoaderPath(active.GOROOT), "src", "time")
	for _, flags := range []string{"", "-trimpath"} {
		req.Env = append(req.Env, "GOFLAGS="+flags)
		for _, hit := range []bool{false, true} {
			c, err := discover[string](t.Context(), req, "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			if m := c.snapshot.meta["time"]; c.reused != hit || m == nil || m.Dir != want {
				t.Fatalf("GOFLAGS=%q, want %s with hit=%t, got %+v with hit=%t", flags, want, hit, m, c.reused)
			}
			if err := c.Store(nil); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestSDKLinkTarget covers a version manager that switches a current
// directory link while leaving the GOROOT spelling and go.env unchanged.
func TestSDKLinkTarget(t *testing.T) {
	req := moduleRequest(t, ".")
	link := filepath.Join(t.TempDir(), "current")
	req.active.GOROOT = link
	root := canonicalLoaderPath(t.TempDir())
	other := canonicalLoaderPath(t.TempDir())
	for _, dir := range []string{root, other} {
		writeTestFile(t, filepath.Join(dir, "src", "bytes", "bytes.go"), "package bytes\n")
	}
	if err := os.Symlink(root, link); err != nil {
		t.Skip(err)
	}
	var in discoveryInputs
	if !in.captureConfig(req, map[string]bool{req.WD: true}) || in.validate() != unchanged {
		t.Fatal("failed to capture the stable SDK")
	}
	pkg := &packageMeta{ImportPath: "bytes", ImportDir: filepath.Join(link, "src", "bytes"), Dir: filepath.Join(root, "src", "bytes")}
	meta := map[string]*packageMeta{"bytes": pkg}
	if !in.matchesModules(t.Context(), req, meta) {
		t.Fatal("rejected a matching SDK link")
	}
	pkg.Dir = filepath.Join(other, "src", "bytes")
	if in.matchesModules(t.Context(), req, meta) {
		t.Error("accepted files from an SDK selected only during go list")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if in.validate() != rediscover {
		t.Error("reused declarations after a persistent SDK switch")
	}
}

// TestLinkedGoDefaults covers an SDK that has its own go.env but
// shares its executable with another installation.
func TestLinkedGoDefaults(t *testing.T) {
	req := moduleRequest(t, ".")
	req.Env = append(req.Env, "GOROOT=")
	source, alias := t.TempDir(), t.TempDir()
	req.toolRoots = []string{alias, source}
	req.active.GOROOT = t.TempDir()
	checkSDKChange(t, req, alias)
	checkSDKChange(t, req, source)
	checkSDKChange(t, req, req.active.GOROOT)
	req.Env = append(req.Env, "GOROOT="+alias)
	checkSDKChange(t, req, req.active.GOROOT)
}

// checkSDKChange proves a warm selection expires even when the command
// is unchanged and only its default toolchain setting changes.
func checkSDKChange(t *testing.T, req goListRequest, root string) {
	t.Helper()
	file := filepath.Join(root, "go.env")
	writeTestFile(t, file, "GOTOOLCHAIN=local\n")
	var inputs discoveryInputs
	if !inputs.captureConfig(req, map[string]bool{req.WD: true}) || inputs.validate() != unchanged {
		t.Fatal("unable to capture SDK defaults")
	}
	writeTestFile(t, file, "GOTOOLCHAIN=go1.27.5\n")
	if inputs.validate() != rediscover {
		t.Errorf("missed a toolchain switch in %s", file)
	}
}

// TestCapturedTarget checks that file selection, type sizes and the cache
// all use the same settings, including overrides of a saved target.
func TestCapturedTarget(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "goenv")
	const saved = "GOOS=linux\nGOARCH=amd64\nGOARCH=386\nCGO_ENABLED=0\n"
	writeTestFile(t, path, saved)
	for _, tc := range []struct {
		path            string
		env             []string
		goos, arch, cgo string
	}{
		{"off", []string{"CGO_ENABLED=0"}, runtime.GOOS, runtime.GOARCH, "0"},
		{path + ".missing", []string{"CGO_ENABLED=0"}, runtime.GOOS, runtime.GOARCH, "0"},
		{path, []string{"GOARCH="}, "linux", "386", "0"},
		{path, []string{"GOOS=windows", "GOARCH=arm", "GOARCH=arm64", "CGO_ENABLED=1"}, "windows", "arm64", "1"},
	} {
		in := discoveryInputs{Config: make(map[string]string)}
		req := moduleRequest(t, ".")
		req.Env = append(req.Env, "GOENV="+tc.path, "GOOS=", "GOARCH=", "CGO_ENABLED=")
		req.Env = append(req.Env, tc.env...)
		var err error
		req.active, err = queryGoEnv(t.Context(), req, false)
		if err != nil {
			t.Fatal(err)
		}
		if !in.captureTarget(req) || in.GOARCH != tc.arch {
			t.Errorf("%s %v: got architecture %q, want %q", tc.path, tc.env, in.GOARCH, tc.arch)
		}
		env := req.active.targetEnv([]string{"GOARCH=", "GOOS="})
		if envValue(env, "GOOS") != tc.goos || envValue(env, "GOARCH") != tc.arch || envValue(env, "CGO_ENABLED") != tc.cgo {
			t.Errorf("selection environment lost the saved target: %v", env)
		}
		digest, tracked := in.Config[tc.path]
		if tracked != (tc.path != "off") || tc.path == path && digest != contentDigest([]byte(saved)) {
			t.Errorf("%s: unexpected configuration fingerprint %v", tc.path, in.Config)
		}
	}
	t.Setenv("WIRE_TARGET_TEST", "inherited")
	if envValue((goEnvironment{GOOS: "linux", GOARCH: "386"}).targetEnv(nil), "WIRE_TARGET_TEST") != "inherited" {
		t.Fatal("an implicit environment lost its process settings")
	}
	for _, invalid := range []string{"relative", dir} {
		in := discoveryInputs{Config: make(map[string]string)}
		if in.captureTarget(goListRequest{Env: []string{"GOENV=" + invalid}}) {
			t.Errorf("accepted GOENV=%s", invalid)
		}
	}
}

// TestDiscoveryTargetRetry changes GOENV for the second listing only. The
// local file set stays fixed, so checking local build tags cannot detect it.
func TestDiscoveryTargetRetry(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	path := filepath.Join(req.WD, "goenv")
	req.Env = append(req.Env, "GOENV="+path, "GOOS=linux", "GOARCH=", "CGO_ENABLED=0", "GOFLAGS=-trimpath", "WIRE_CACHE_DIR="+t.TempDir())
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"syscall\"\n")
	writeTestFile(t, path, "GOARCH=amd64\n")
	listings, captures := 0, 0
	ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
		switch label {
		case "loader.discovery.cache_build.wall":
			captures++
			if captures == 1 {
				writeTestFile(t, path, "GOARCH=386\n")
			}
		case "loader.discovery.golist.wall":
			listings++
			if listings == 2 {
				writeTestFile(t, path, "GOARCH=amd64\n")
			}
		}
	})
	got, err := discover[string](ctx, req, "test", nil)
	if err != nil || listings != 2 || captures != 2 {
		t.Fatalf("expected one retry, got %d listings, %d captures and %v", listings, captures, err)
	}
	if err := got.Store(nil); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := listPackages(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	cached := readRequest[string](got.path)
	if cached == nil || !reflect.DeepEqual(cached.snapshot.meta["syscall"].GoFiles, fresh["syscall"].GoFiles) {
		t.Fatal("retry did not cache the selected architecture's syscall files")
	}
}

// TestGoBuildSettings verifies that the module scan cannot bypass checks
// Go performs even for a package with no native imports.
func TestGoBuildSettings(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir(), "CC=cc", "CXX=c++", "FC=")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\n")
	path := filepath.Join(req.WD, "goenv")
	writeTestFile(t, path, "FC=./tools/fc\n")
	if _, err := runGoList(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ setting, want string }{
		{"CC=./tools/cc", "./tools/cc"},
		{"CXX=bin/c++", "bin/c++"},
		{"FC=./tools/fc", "./tools/fc"},
		{"GOENV=" + path, "./tools/fc"},
		{`CC="unterminated`, "CC"},
		{"GOROOT=" + filepath.Join(req.WD, "absent"), "absent"},
		{"GOEXPERIMENT=unknownexperiment", "unknownexperiment"},
		{"CC=cc -Os", ""},
	} {
		for _, fresh := range []bool{false, true} {
			r := req
			r.Fresh = fresh
			r.Env = append(req.Env, tc.setting)
			_, err := runGoList(t.Context(), r)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("%s, fresh=%v: wanted %q, got %v", tc.setting, fresh, tc.want, err)
			}
		}
	}
}

// TestUnsupportedTarget catches invalid platform pairs even when the
// injector has no imports that would otherwise reveal the mismatch.
func TestUnsupportedTarget(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	path := filepath.Join(req.WD, "goenv")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\n")
	writeTestFile(t, path, "GOOS=darwin\nGOARCH=386\n")
	for _, env := range [][]string{
		{"GOOS=darwin", "GOARCH=386"},
		{"GOENV=" + path, "GOOS=", "GOARCH="},
	} {
		r := req
		r.Env = append(req.Env, env...)
		for _, fresh := range []bool{false, true} {
			r.Fresh = fresh
			if _, err := runGoList(t.Context(), r); err == nil || !strings.Contains(err.Error(), "unsupported GOOS/GOARCH pair darwin/386") {
				t.Errorf("fresh=%v %v: expected an unsupported target error, got %v", fresh, env, err)
			}
		}
	}
}

// TestTargetQueries checks that native targets require no subprocess and
// that a failed platform lookup cannot silently authorize a cross-build.
func TestTargetQueries(t *testing.T) {
	req := moduleRequest(t, ".")
	req.Env = append(req.Env, "GOOS=bad os", "GOARCH=")
	if err := validateTarget(t.Context(), req); err == nil || !strings.Contains(err.Error(), "unexpected go env") {
		t.Fatalf("malformed target: %v", err)
	}
	req.WD = filepath.Join(req.WD, "absent")
	if err := validateTarget(t.Context(), req); err == nil || !strings.Contains(err.Error(), "go env GOOS GOARCH") {
		t.Fatalf("failed target query: %v", err)
	}
	req.Env = append(req.Env, "GOOS=unknown", "GOARCH=amd64")
	if err := validateTarget(t.Context(), req); err == nil || !strings.Contains(err.Error(), "go tool dist list") {
		t.Fatalf("failed port lookup: %v", err)
	}
	req.Env = append(req.Env, "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH)
	if err := validateTarget(t.Context(), req); err != nil {
		t.Fatalf("queried Go for a known native target: %v", err)
	}
}

// TestRequestModuleReplacement requires a fresh selection when an editor
// preserves both size and modification time across a local replacement.
func TestRequestModuleReplacement(t *testing.T) {
	for _, mode := range []string{cachepolicy.ModeMTime, cachepolicy.ModeContent} {
		t.Run(mode, func(t *testing.T) {
			defer cachepolicy.SetForTest(mode)()
			dir := t.TempDir()
			path := filepath.Join(dir, "go.mod")
			const before = "module example.com/app\nreplace example.com/lib => ./libA\n"
			writeTestFile(t, path, before)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			req := goListRequest{WD: dir, Env: []string{"GOWORK=off", "GOENV=off"}}
			var in discoveryInputs
			if !in.captureConfig(req, map[string]bool{dir: true}) || in.validate() != unchanged {
				t.Fatal("could not reuse the original module")
			}
			writeTestFile(t, path, strings.Replace(before, "libA", "libB", 1))
			if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if in.validate() != rediscover {
				t.Fatal("reused the previous local replacement")
			}
		})
	}
}

// TestDiscoveryDuringReplacement checks the module file before Go resolves a
// local dependency. A same-size edit must not bind the new path to old files.
func TestDiscoveryDuringReplacement(t *testing.T) {
	req := moduleRequest(t, ".")
	req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir())
	req.sourceOnly = true
	const mod = "module example.org/app\n\ngo 1.25.0\n\nrequire example.org/lib v0.0.0\nreplace example.org/lib => ./first\n"
	path := filepath.Join(req.WD, "go.mod")
	writeTestFile(t, path, mod)
	writeTestFile(t, filepath.Join(req.WD, "main.go"), "package app\nimport _ \"example.org/lib\"\n")
	for _, name := range []string{"first", "other"} {
		writeTestFile(t, filepath.Join(req.WD, name, "go.mod"), "module example.org/lib\n\ngo 1.25.0\n")
		writeTestFile(t, filepath.Join(req.WD, name, "lib.go"), "package lib\n")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	saved := false
	ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
		if !saved && label == "loader.discovery.golist.wall" {
			saved = true
			writeTestFile(t, path, strings.Replace(mod, "first", "other", 1))
			if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
		}
	})
	got, err := discover[string](ctx, req, "test", nil)
	if err != nil || !saved {
		t.Fatalf("discovery failed or missed the replacement: %v", err)
	}
	if m := got.snapshot.meta["example.org/lib"]; m == nil || filepath.Base(m.Dir) != "other" || got.path == "" {
		t.Fatalf("expected the second module, got %+v", m)
	}
}

// TestDiscoveryReplacementUndo changes the selected module only while Go
// resolves imports. Hashing go.mod before and after sees identical bytes.
func TestDiscoveryReplacementUndo(t *testing.T) {
	const version = "require example.org/lib v1.0.0\n"
	const app = "module example.org/app\ngo 1.25.0\n"
	const manifest = app + version
	const dirs = "replace example.org/lib => ./first\nreplace example.org/unused => ./other\n"
	for _, tc := range []struct{ name, file, original, from, to string }{
		{"requirement", "go.mod", app + dirs, app, manifest},
		{"version", "go.mod", manifest + "replace example.org/lib v1.0.0 => ./first\nreplace example.org/lib v1.0.1 => ./other\n", version, "require example.org/lib v1.0.1\n"},
		{"directory", "go.mod", manifest + dirs, "./first", "./other"},
		{"workspace", "go.work", "go 1.25.0\nuse .\n" + dirs, "./first", "./other"},
		{"member", "go.work", "go 1.25.0\nuse (\n.\n./first\n)\nreplace example.org/unused => ./other\n", "./first", "./other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := moduleRequest(t, ".")
			req.sourceOnly = true
			mod := filepath.Join(req.WD, tc.file)
			if tc.file == "go.work" {
				req.Env = append(req.Env, "GOWORK="+mod)
				writeTestFile(t, filepath.Join(req.WD, "go.mod"), manifest)
			}
			writeTestFile(t, mod, tc.original)
			writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib\"\n")
			for _, dir := range []string{"first", "other"} {
				writeTestFile(t, filepath.Join(req.WD, dir, "go.mod"), "module example.org/lib\ngo 1.25.0\n")
				writeTestFile(t, filepath.Join(req.WD, dir, "lib.go"), "package lib\n")
			}
			checkModuleUndo(t, req, mod, tc.original, strings.Replace(tc.original, tc.from, tc.to, 1))
		})
	}
}

// checkModuleUndo compares the first selection and the next cache lookup
// to Go's selection before a temporary manifest change.
func checkModuleUndo(t *testing.T, req goListRequest, path, original, temporary string) {
	t.Helper()
	req.Env = append(req.Env, "GOPROXY=off", "WIRE_CACHE_DIR="+t.TempDir())
	initial, err := goList(t.Context(), req)
	want := initial["example.org/lib"]
	if err != nil || want == nil {
		t.Fatalf("missing reference selection: %v", err)
	}
	edited, restored := false, false
	ctx := WithTiming(t.Context(), func(label string, _ time.Duration) {
		if !edited && (label == "loader.discovery.module.wall" || strings.HasPrefix(label, "loader.discovery.full=")) {
			writeTestFile(t, path, temporary)
			edited = true
		}
		if edited && !restored && label == "loader.discovery.golist.wall" {
			writeTestFile(t, path, original)
			restored = true
		}
	})
	for run := range 2 {
		meta, err := runGoList(ctx, req)
		if err != nil || !restored {
			t.Fatalf("did not complete the edit and undo: %v", err)
		}
		got := meta["example.org/lib"]
		if got == nil || !reflect.DeepEqual(got.Module, want.Module) || (got.Error == nil) != (want.Error == nil) {
			t.Errorf("run %d kept a temporary selection of example.org/lib: %+v, want %+v", run+1, got, want)
		}
	}
}

// TestVendorDirectoryChange covers the interval when vendor exists but
// modules.txt has not been written. Go can already select vendor mode.
func TestVendorDirectoryChange(t *testing.T) {
	for _, layout := range []string{"module", "workspace"} {
		t.Run(layout, func(t *testing.T) {
			req := moduleRequest(t, "./inject")
			root := req.WD
			if layout == "workspace" {
				work := filepath.Join(root, "go.work")
				writeTestFile(t, work, "go 1.25.0\nuse ./app\n")
				req.Env = append(req.Env, "GOWORK="+work)
				req.WD = filepath.Join(root, "app")
			}
			req.sourceOnly = true
			req.Env = append(req.Env, "GOPROXY=off", "WIRE_CACHE_DIR="+t.TempDir())
			writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\n")
			writeTestFile(t, filepath.Join(req.WD, "inject/app.go"), "package inject\n")
			path := primeGenerationCache(t, req)
			if err := os.Mkdir(filepath.Join(root, "vendor"), 0o755); err != nil {
				t.Fatal(err)
			}
			if readRequest[string](path) != nil {
				t.Fatal("reused the old selection after vendor appeared")
			}
			if err := os.Remove(filepath.Join(root, "vendor")); err != nil {
				t.Fatal(err)
			}
			if readRequest[string](path) == nil {
				t.Fatal("the original selection should be valid again after undo")
			}
		})
	}
}

// TestCompetingLocalModule checks that even a module which supplied no
// packages in the original graph can introduce an ambiguous import.
func TestCompetingLocalModule(t *testing.T) {
	for _, layout := range []string{"replacement", "workspace"} {
		t.Run(layout, func(t *testing.T) {
			req := moduleRequest(t, ".")
			req.sourceOnly = true
			req.Env = append(req.Env, "GOPROXY=off", "WIRE_CACHE_DIR="+t.TempDir())
			mod := `module example.org/app
go 1.25.0
require example.org/lib v1.0.0
require example.org/lib/sub v1.0.0
`
			if layout == "workspace" {
				work := filepath.Join(req.WD, "go.work")
				writeTestFile(t, work, "go 1.25.0\nuse (\n.\n./parent\n./child\n)\n")
				req.Env = append(req.Env, "GOWORK="+work)
			} else {
				mod += "replace example.org/lib => ./parent\nreplace example.org/lib/sub => ./child\n"
			}
			writeTestFile(t, filepath.Join(req.WD, "go.mod"), mod)
			writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib/sub/dep\"\n")
			writeTestFile(t, filepath.Join(req.WD, "parent/go.mod"), "module example.org/lib\ngo 1.25.0\n")
			writeTestFile(t, filepath.Join(req.WD, "child/go.mod"), "module example.org/lib/sub\ngo 1.25.0\n")
			writeTestFile(t, filepath.Join(req.WD, "child/dep/dep.go"), "package dep\n")
			path := primeGenerationCache(t, req)
			dir := filepath.Join(req.WD, "parent/sub/dep")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			// Even an empty competing directory can acquire a Go file without
			// changing any of the directories in the selected graph.
			next, err := discover[string](t.Context(), req, "test", nil)
			if err != nil {
				t.Fatal(err)
			}
			if next.path != "" {
				t.Fatal("cached a selection with an existing competing directory")
			}
			writeTestFile(t, filepath.Join(dir, "dep.go"), "package dep\n")
			if readRequest[string](path) != nil {
				t.Fatal("reused the old selection after a competing package appeared")
			}
		})
	}
}

// TestNestedModuleCache keeps a real submodule fast while its go.mod
// prevents the parent from supplying the same package.
func TestNestedModuleCache(t *testing.T) {
	for _, layout := range []string{"replacement", "workspace"} {
		t.Run(layout, func(t *testing.T) {
			req := moduleRequest(t, ".")
			req.sourceOnly = true
			req.Env = append(req.Env, "GOPROXY=off", "WIRE_CACHE_DIR="+t.TempDir())
			const child = "example.org/app/lib"
			if layout == "workspace" {
				work := filepath.Join(req.WD, "go.work")
				writeTestFile(t, work, "go 1.25.0\nuse (\n.\n./lib\n)\n")
				req.Env = append(req.Env, "GOWORK="+work)
			} else {
				writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire "+child+" v1.0.0\nreplace "+child+" => ./lib\n")
			}
			mod := filepath.Join(req.WD, "lib/go.mod")
			writeTestFile(t, mod, "module "+child+"\ngo 1.25.0\n")
			writeTestFile(t, filepath.Join(req.WD, "lib/db/db.go"), "package db\n")
			writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \""+child+"/db\"\n")
			path := primeGenerationCache(t, req)
			if err := os.Remove(mod); err != nil {
				t.Fatal(err)
			}
			if readRequest[string](path) != nil {
				t.Fatal("reused the nested selection after its go.mod disappeared")
			}
		})
	}
}

// TestStandardLibraryOverlap covers a standard import with no Module
// metadata. A local module named net can still make net/url ambiguous.
func TestStandardLibraryOverlap(t *testing.T) {
	req := moduleRequest(t, "./inject")
	req.sourceOnly = true
	req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir())
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module net\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(req.WD, "inject/app.go"), "package inject\nimport _ \"net/url\"\n")
	path := primeGenerationCache(t, req)
	writeTestFile(t, filepath.Join(req.WD, "url/url.go"), "package url\n")
	if readRequest[string](path) != nil {
		t.Fatal("missed a new local package with the same path as net/url")
	}
}

// TestWorkspaceVendorEdit checks the vendor tree above a workspace member.
// A changed provider must invalidate generated output even without a go.mod edit.
func TestWorkspaceVendorEdit(t *testing.T) {
	req := moduleRequest(t, ".")
	root := req.WD
	work := filepath.Join(root, "go.work")
	req.WD = filepath.Join(root, "app")
	req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir(), "GOWORK="+work, "GOPROXY=off")
	req.sourceOnly = true
	writeTestFile(t, work, "go 1.25.0\nuse ./app\n")
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\n")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib\"\n")
	writeTestFile(t, filepath.Join(root, "vendor/modules.txt"), "## workspace\n# example.org/lib v1.0.0\n## explicit; go 1.25.0\nexample.org/lib\n")
	provider := filepath.Join(root, "vendor/example.org/lib/lib.go")
	writeTestFile(t, provider, "package lib\nfunc New(n int) int { return n }\n")
	path := primeGenerationCache(t, req)
	writeTestFile(t, provider, "package lib\nfunc New() int { return 0 }\n")
	if hit := readRequest[string](path); hit != nil && len(hit.Results) != 0 {
		t.Fatal("reused generated output after a vendored signature changed")
	}
}

// TestWorkspaceRelativeReplacement protects cache hits when Go reports a
// module's relative replacement from the enclosing workspace directory.
func TestWorkspaceRelativeReplacement(t *testing.T) {
	req := moduleRequest(t, ".")
	work := filepath.Join(req.WD, "go.work")
	writeTestFile(t, work, "go 1.25.0\nuse ./app\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/go.mod"), "module example.org/lib\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/lib.go"), "package lib\n")
	req.WD = filepath.Join(req.WD, "app")
	req.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir(), "GOWORK="+work)
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\nreplace example.org/lib => ../lib\n")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib\"\n")
	got, err := discover[string](t.Context(), req, "test", nil)
	if err != nil || got.path == "" {
		t.Fatalf("stable replacement was uncacheable: %v", err)
	}
	// A workspace-wide replacement also overrides a version-specific
	// directive in a member module.
	writeTestFile(t, work, "go 1.25.0\nuse ./app\nreplace example.org/lib => ./lib\n")
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\nreplace example.org/lib v1.0.0 => ../other\n")
	got, err = discover[string](t.Context(), req, "test", nil)
	if err != nil || got.path == "" {
		t.Fatalf("workspace override was uncacheable: %v", err)
	}
}

// TestWorkspaceUpgrade exercises direct and transitive upgrades from a
// sibling. Once Go has selected a version, the next run should reuse it.
func TestWorkspaceUpgrade(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	work := filepath.Join(req.WD, "go.work")
	req.Env = append(req.Env, "GOWORK="+work, "WIRE_CACHE_DIR="+t.TempDir())
	const replacements = "replace example.org/lib => ./lib\nreplace example.org/bridge => ./bridge\n"
	const app = "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\n"
	writeTestFile(t, work, "go 1.25.0\nuse (\n.\n./sibling\n)\n"+replacements)
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), app)
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib\"\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/go.mod"), "module example.org/lib\ngo 1.16\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/lib.go"), "package lib\n")
	writeTestFile(t, filepath.Join(req.WD, "bridge/go.mod"), "module example.org/bridge\ngo 1.16\nrequire example.org/lib v1.2.0\n")

	listings, queries := 0, 0
	ctx := WithTiming(t.Context(), func(label string, elapsed time.Duration) {
		if label == "loader.discovery.golist.wall" && elapsed > 0 {
			listings++
		}
		if label == "loader.discovery.versions.wall" {
			queries++
		}
	})
	sibling := filepath.Join(req.WD, "sibling/go.mod")
	const manifest = "module example.org/sibling\ngo 1.25.0\nrequire example.org/"
	for _, tc := range []struct{ require, want string }{
		{"lib v1.1.0", "v1.1.0"},
		{"lib v1.0.0", "v1.0.0"},
		{"bridge v1.0.0", "v1.2.0"},
	} {
		writeTestFile(t, sibling, manifest+tc.require+"\n")
		for _, want := range []int{1, 0} {
			listings, queries = 0, 0
			meta, err := runGoList(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			got := meta["example.org/lib"]
			if got == nil || got.Module == nil || got.Module.Version != tc.want {
				t.Fatalf("requiring %s should select lib %s, got %+v", tc.require, tc.want, got)
			}
			if listings != want || queries != want {
				t.Errorf("requiring %s used %d package listings and %d version queries, want %d of each", tc.require, listings, queries, want)
			}
		}
	}
	checkModuleUndo(t, req, sibling, manifest+"bridge v1.0.0\n", manifest+"lib v1.0.0\n")

	// A single-member workspace still uses the workspace build list.
	writeTestFile(t, work, "go 1.25.0\nuse .\n"+replacements)
	mod := filepath.Join(req.WD, "go.mod")
	const withBridge = app + "require example.org/bridge v1.0.0\n"
	writeTestFile(t, mod, withBridge)
	checkModuleUndo(t, req, mod, withBridge, app)
}

// TestModuleVersionQueryFailure refuses partial answers when Go rejects a
// query or its output ends in the middle of the next module.
func TestModuleVersionQueryFailure(t *testing.T) {
	req := moduleRequest(t, ".")
	want := map[string]string{"example.org/lib": "v1.0.0"}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if confirmModuleVersions(t.Context(), req, want) {
		t.Fatal("accepted versions without a Go command")
	}
	if runtime.GOOS == "windows" {
		return
	}
	script := "#!/bin/sh\necho '{\"Path\":\"example.org/lib\",\"Version\":\"v1.0.0\"} {'\n"
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	if confirmModuleVersions(t.Context(), req, want) {
		t.Fatal("accepted partial module output")
	}
}

// TestModuleDirectoryAlias allows Go to report a symlink to a module, but
// rejects the same path once it refers to another checkout.
func TestModuleDirectoryAlias(t *testing.T) {
	req := moduleRequest(t, ".")
	link := filepath.Join(t.TempDir(), "checkout")
	if err := os.Symlink(req.WD, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\nreplace example.org/lib => ./lib\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/go.mod"), "module example.org/lib\ngo 1.25.0\n")
	var inputs discoveryInputs
	if !inputs.captureConfig(req, nil) {
		t.Fatal("could not capture module settings")
	}
	modules := []*goListModule{
		{Path: "example.org/app", Main: true, Dir: link, GoVersion: "1.25.0"},
		{Path: "example.org/lib", Version: "v1.0.0", Replace: &goListModule{Dir: filepath.Join(link, "lib")}},
	}
	check := func(linked bool) {
		t.Helper()
		for _, mod := range modules {
			meta := map[string]*packageMeta{mod.Path: {Module: mod}}
			if inputs.matchesModules(t.Context(), req, meta) != linked {
				t.Errorf("module %s with original checkout %t was misidentified", mod.Path, linked)
			}
		}
	}
	check(true)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	check(false)
}

// TestExcludedRequirement rejects the version Go saw while an exclusion
// was temporarily absent, even if that version is still listed in require.
func TestExcludedRequirement(t *testing.T) {
	req := moduleRequest(t, ".")
	req.Env = append(req.Env, "GOPROXY=off", "GOFLAGS=-mod=readonly")
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\nexclude example.org/lib v1.0.0\n")
	var inputs discoveryInputs
	if !inputs.captureConfig(req, nil) {
		t.Fatal("could not capture module settings")
	}
	m := &goListModule{Path: "example.org/lib", Version: "v1.0.0"}
	if inputs.matchesModules(t.Context(), req, map[string]*packageMeta{m.Path: {Module: m}}) {
		t.Fatal("trusted a requirement that go.mod excludes")
	}
}

// TestSelectedModuleVersion rejects a transient upgrade even when neither
// version needs a local replacement directory.
func TestSelectedModuleVersion(t *testing.T) {
	req := moduleRequest(t, ".")
	req.Env = append(req.Env, "GOPROXY=off")
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.0.0\nreplace example.org/lib v1.0.1 => example.org/fork v1.2.0\n")
	var inputs discoveryInputs
	if !inputs.captureConfig(req, nil) {
		t.Fatal("could not capture module settings")
	}
	m := &goListModule{Path: "example.org/lib", Version: "v1.0.0"}
	meta := map[string]*packageMeta{m.Path: {Module: m}}
	if !inputs.matchesModules(t.Context(), req, meta) {
		t.Fatal("unrelated version-specific replacement affected selection")
	}
	m.Version = "v1.0.2"
	if inputs.matchesModules(t.Context(), req, meta) {
		t.Fatal("accepted the temporary version")
	}
	m.Version = "v1.0.1"
	m.Replace = &goListModule{Path: "example.org/fork", Version: "v1.2.0"}
	if !inputs.replacementMatches(m) {
		t.Fatal("rejected the matching versioned replacement")
	}
	m.Replace.Version = "v1.2.1"
	if inputs.replacementMatches(m) {
		t.Fatal("accepted the wrong replacement version")
	}
}

// TestRequestGoEnv keeps an embedded caller's settings separate from the
// process defaults. Changing the caller's GOENV can switch the selected files.
func TestRequestGoEnv(t *testing.T) {
	req := moduleRequest(t, ".")
	home := canonicalLoaderPath(t.TempDir())
	req.Env = append(req.Env, "HOME="+home, "APPDATA="+home, "XDG_CONFIG_HOME="+home,
		"GOARCH=", "GOENV=", "CGO_ENABLED=0", "WIRE_CACHE_DIR="+t.TempDir())
	req.sourceOnly = true
	out, err := goCommand(t.Context(), req, "env", "GOENV").Output()
	config := strings.TrimSpace(string(out))
	if err != nil || !isWorkspacePackage(home, config) {
		t.Fatalf("Go did not select a settings file under the caller's home: %q, %v", config, err)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		writeTestFile(t, filepath.Join(req.WD, "app_"+arch+".go"), "package app\n")
	}
	for _, arch := range []string{"amd64", "arm64", "amd64"} {
		writeTestFile(t, config, "GOARCH="+arch+"\n")
		meta, err := runGoList(t.Context(), req)
		got := meta["example.org/app"]
		want := filepath.Join(req.WD, "app_"+arch+".go")
		if err != nil || got == nil || !reflect.DeepEqual(got.GoFiles, []string{want}) {
			t.Fatalf("wanted %s, got %+v, %v", want, got, err)
		}
	}
}

// TestReplacementRequirements prevents a temporary valid graph from hiding
// a go.mod update after a local replacement restores a higher requirement.
func TestReplacementRequirements(t *testing.T) {
	req := moduleRequest(t, ".")
	req.sourceOnly = true
	req.Env = append(req.Env, "GOPROXY=off", "GOFLAGS=-mod=readonly")
	const app = `module example.org/app
go 1.25.0
require example.org/lib v1.0.0
require example.org/bridge v1.0.0
replace example.org/lib => ./lib
replace example.org/bridge => ./bridge
`
	root := filepath.Join(req.WD, "go.mod")
	writeTestFile(t, root, app)
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\nimport _ \"example.org/lib\"\nimport _ \"example.org/bridge\"\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/go.mod"), "module example.org/lib\ngo 1.16\n")
	writeTestFile(t, filepath.Join(req.WD, "lib/lib.go"), "package lib\n")
	writeTestFile(t, filepath.Join(req.WD, "bridge/bridge.go"), "package bridge\n")
	mod := filepath.Join(req.WD, "bridge/go.mod")
	const manifest = "module example.org/bridge\ngo 1.16\nrequire example.org/lib "
	writeTestFile(t, mod, manifest+"v1.0.0\n")
	meta, err := goList(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		main, content string
		match         bool
	}{
		{app, manifest + "v1.0.0\n", true},
		{app, manifest + "v1.2.0\n", false},
		{app + "exclude example.org/lib v1.2.0\n", manifest + "v1.2.0\n", true},
		{app + "exclude example.org/other v1.2.0\n", manifest + "v1.2.0\n", false},
		{app, "module example.org/bridge\ngo 1.26.0\n", false},
		{app, "module example.org/bridge\ngo 1.25.0\n", true},
		{strings.Replace(app, "go 1.25.0", "go 1.99.0", 1), manifest + "v1.0.0\n", false},
		{app, "invalid go.mod\n", false},
		{app, "", false},
	} {
		writeTestFile(t, root, tc.main)
		if tc.content == "" {
			if err := os.Remove(mod); err != nil {
				t.Fatal(err)
			}
		} else {
			writeTestFile(t, mod, tc.content)
		}
		var inputs discoveryInputs
		if !inputs.captureConfig(req, nil) {
			t.Fatal("could not capture module settings")
		}
		if inputs.matchesModules(t.Context(), req, meta) != tc.match {
			t.Errorf("unexpected selection for main %q and replacement %q", tc.main, tc.content)
		}
	}
}

// TestImplicitGoVersion checks that both forms of a missing go directive
// allow a warm hit, including when Go selects a standalone vendor tree.
func TestImplicitGoVersion(t *testing.T) {
	req := moduleRequest(t, "example.org/app")
	req.sourceOnly = true
	writeTestFile(t, filepath.Join(req.WD, "go.mod"), "module example.org/app\n")
	writeTestFile(t, filepath.Join(req.WD, "app.go"), "package app\n")
	work := filepath.Join(req.WD, "go.work")
	writeTestFile(t, work, "go 1.25.0\nuse .\n")
	for _, tc := range []struct{ name, work, flags string }{
		{"vendor", "off", "-mod=vendor"},
		{"readonly", "off", "-mod=readonly"},
		{"workspace", work, "-mod=readonly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := req
			r.Env = append(req.Env, "WIRE_CACHE_DIR="+t.TempDir(), "GOWORK="+tc.work, "GOFLAGS="+tc.flags)
			primeGenerationCache(t, r)
		})
	}
}

// primeGenerationCache proves the initial selection supports a warm hit
// before a test checks whether an edit invalidates it.
func primeGenerationCache(t *testing.T, req goListRequest) string {
	t.Helper()
	c, err := discover[string](t.Context(), req, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Store([]string{"generated"}); err != nil {
		t.Fatal(err)
	}
	if hit := readRequest[string](c.path); hit == nil || len(hit.Results) == 0 {
		t.Fatal("unchanged request did not reuse generated output")
	}
	return c.path
}
