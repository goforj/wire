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
	"encoding/json"
	"fmt"
	"go/build"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// goListFields excludes transitive dependency lists and other data that would
// otherwise be encoded and discarded for every package in the graph.
const goListFields = "ImportPath,Name,Dir,DepOnly,Export,GoFiles,CgoFiles,CgoPkgConfig,EmbedPatterns,SwigFiles,SwigCXXFiles,CompiledGoFiles,Imports,ImportMap,Module,Error"

// goEnvironment keeps file selection and type sizes on the same settings,
// even if a version manager switches toolchains during discovery.
type goEnvironment struct {
	GOVERSION, GOROOT, GOMOD, GOMODCACHE, GOWORK, GOOS, GOARCH string
	CGO_ENABLED, GOFLAGS, GOEXPERIMENT, GOAMD64, GOARM64       string
	CC, CXX, FC                                                string
	digest                                                     string
	launcher                                                   bool
}

type goListRequest struct {
	// sourceOnly asks for package membership without building compiler exports.
	sourceOnly bool
	// bindings supplies the original package directories before Go runs cgo.
	bindings map[string]*packageMeta
	// toolRoots lists the SDKs whose defaults can affect this selection.
	toolRoots    []string
	active       goEnvironment
	Fresh        bool
	WD           string
	Env          []string
	Tags         string
	Patterns     []string
	SkipCompiled bool
}

// wireBuildTags preserves Wire's original space prefix for quoted and
// whitespace-separated tags. A comma list needs Go's comma parser instead.
func wireBuildTags(tags string) string {
	if tags == "" {
		return "wireinject"
	}
	if strings.Contains(tags, ",") {
		return "wireinject," + tags
	}
	return "wireinject " + tags
}

// runGoList shares input validation with generation for callers that only need metadata.
func runGoList(ctx context.Context, req goListRequest) (map[string]*packageMeta, error) {
	if req.Fresh {
		meta, _, err := listPackages(ctx, req)
		return meta, err
	}
	cache, err := discover[struct{}](ctx, req, "", nil)
	if err != nil {
		return nil, err
	}
	if !cache.reused {
		_ = cache.Store(nil)
	}
	return cache.snapshot.meta, nil
}

// listPackages returns the build context that selected local files in process.
// A nil context means the Go command owns file selection.
func listPackages(ctx context.Context, req goListRequest) (map[string]*packageMeta, *build.Context, error) {
	// Go's metadata-only list skips the builder's check for mixed delimiters.
	if strings.Contains(req.Tags, ",") && strings.ContainsAny(req.Tags, " '") {
		return nil, nil, fmt.Errorf("-tags space-separated list contains comma")
	}
	if req.SkipCompiled && ModeFromEnv(req.Env) == ModeAuto {
		graph, err := listModule(ctx, req)
		if err == nil {
			return graph.packages, &graph.build, nil
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		debugf(ctx, "loader.discovery.full=%q", err)
	}
	if err := checkOverlay(ctx, req); err != nil {
		return nil, nil, err
	}
	if req.sourceOnly && req.SkipCompiled {
		if err := validateTarget(ctx, req); err != nil {
			return nil, nil, err
		}
	}
	meta, err := goList(ctx, req)
	return meta, nil, err
}

// checkOverlay runs before handing selection to Go. The module scan accepts
// only simple flags, but Go can select files that differ from the bytes Wire reads.
func checkOverlay(ctx context.Context, req goListRequest) error {
	flags := req.active.GOFLAGS
	if req.active.digest == "" {
		out, err := goOutput(ctx, req, "env", "GOFLAGS")
		if err != nil {
			return fmt.Errorf("go env GOFLAGS: %w", err)
		}
		flags = string(out)
	}
	if hasOverlay(flags) {
		return fmt.Errorf("Wire cannot read Go's -overlay replacements. Save the files to disk and remove -overlay from GOFLAGS before running Wire")
	}
	return nil
}

// validateTarget restores the target check Go skips when listing metadata
// without compiler exports. Only cross-builds need the toolchain's port list.
func validateTarget(ctx context.Context, req goListRequest) error {
	goos, arch := envValue(req.Env, "GOOS"), envValue(req.Env, "GOARCH")
	if goos == "" || arch == "" {
		out, err := goOutput(ctx, req, "env", "GOOS", "GOARCH")
		if err != nil {
			return fmt.Errorf("go env GOOS GOARCH: %w", err)
		}
		fields := strings.Fields(string(out))
		if len(fields) != 2 {
			return fmt.Errorf("unexpected go env GOOS GOARCH output %q", out)
		}
		goos, arch = fields[0], fields[1]
	}
	if goos == runtime.GOOS && arch == runtime.GOARCH {
		return nil
	}
	// The Go builder also recognizes ports marked as broken by dist.
	out, err := goOutput(ctx, req, "tool", "dist", "list", "-broken")
	if err != nil {
		return fmt.Errorf("go tool dist list: %w", err)
	}
	target := goos + "/" + arch
	if !slices.Contains(strings.Fields(string(out)), target) {
		return fmt.Errorf("go: unsupported GOOS/GOARCH pair %s", target)
	}
	return nil
}

// commandEnv preserves the PWD that os/exec sets for a command with an
// implicit environment. Adding build flags must not change its workspace.
func (req goListRequest) commandEnv() []string {
	if len(req.Env) != 0 {
		return req.Env
	}
	return (&exec.Cmd{Dir: req.WD}).Environ()
}

// goCommand keeps each query in the caller's build environment and directory.
func goCommand(ctx context.Context, req goListRequest, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = req.WD
	if len(req.Env) > 0 {
		cmd.Env = req.Env
	}
	return cmd
}

// goOutput keeps Go's explanation of a missing SDK or invalid build setting
// separate from the machine-readable response.
func goOutput(ctx context.Context, req goListRequest, args ...string) ([]byte, error) {
	out, err := goCommand(ctx, req, args...).Output()
	if exit, ok := err.(*exec.ExitError); ok && len(exit.Stderr) > 0 {
		return nil, fmt.Errorf("%w: %s", err, bytes.TrimSpace(exit.Stderr))
	}
	return out, err
}

// resolvePath anchors paths reported by Go to its working directory.
// Resolve links in that directory before applying a leading "..".
func (req goListRequest) resolvePath(path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(canonicalLoaderPath(req.WD), path)
}

// queryGoEnv lets Go resolve saved settings, SDK defaults and launcher
// overrides. Only the digest of the reply is saved for a launcher.
func queryGoEnv(ctx context.Context, req goListRequest, launcher bool) (goEnvironment, error) {
	label := "loader.discovery.sdk.wall"
	if launcher {
		label = "loader.discovery.launcher.wall"
	}
	defer logTiming(ctx, label, time.Now())
	out, err := goCommand(ctx, req, "env", "-json", "GOVERSION", "GOROOT", "GOMOD", "GOMODCACHE",
		"GOWORK", "GOOS", "GOARCH", "CGO_ENABLED", "GOFLAGS", "GOEXPERIMENT", "GOAMD64",
		"GOARM64", "GO386", "GOARM", "GOMIPS", "GOMIPS64", "GOPPC64", "GORISCV64", "GOWASM", "CC", "CXX", "FC").Output()
	if err != nil {
		return goEnvironment{}, err
	}
	var env goEnvironment
	if err := json.Unmarshal(out, &env); err != nil {
		return goEnvironment{}, err
	}
	if env.GOVERSION == "" || env.GOROOT == "" || env.GOOS == "" || env.GOARCH == "" || env.CGO_ENABLED == "" {
		return goEnvironment{}, fmt.Errorf("incomplete go env response")
	}
	env.GOROOT = req.resolvePath(env.GOROOT)
	env.digest = contentDigest(out)
	env.launcher = launcher
	return env, nil
}

// confirmModuleVersions checks Go's build list without rediscovering
// packages. A failed or partial query cannot authorize a cache write.
func confirmModuleVersions(ctx context.Context, req goListRequest, want map[string]string) bool {
	start := time.Now()
	defer logTiming(ctx, "loader.discovery.versions.wall", start)
	args := append([]string{"list", "-m", "-json=Path,Version", "--"}, slices.Sorted(maps.Keys(want))...)
	out, err := goCommand(ctx, req, args...).Output()
	if err != nil {
		debugf(ctx, "loader.discovery.versions=%q", err)
		return false
	}
	versions := make(map[string]string, len(want))
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var m goListModule
		err := dec.Decode(&m)
		if err == io.EOF {
			return maps.Equal(want, versions)
		}
		if err != nil {
			debugf(ctx, "loader.discovery.versions=%q", err)
			return false
		}
		versions[m.Path] = m.Version
	}
}

// packageSelectionEnv asks Go to read build constraints from disk. Its
// directory index can select stale files after a checkout preserves sizes
// and timestamps. Limit the setting to the child process selecting packages.
func packageSelectionEnv(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env)+1)
	var debug string
	for _, setting := range env {
		if value, ok := strings.CutPrefix(setting, "GODEBUG="); ok {
			debug = value
			continue
		}
		out = append(out, setting)
	}
	if debug != "" {
		debug += ","
	}
	return append(out, "GODEBUG="+debug+"goindex=0")
}

// goList can resolve workspace, replacement and vendor layouts without
// asking the compiler to build archives just to discover the selected files.
func goList(ctx context.Context, req goListRequest) (map[string]*packageMeta, error) {
	req.Env = packageSelectionEnv(req.commandEnv())
	return queryGoList(ctx, req)
}

// queryGoList uses the caller's index policy. Only a dependency query that
// independently checks local replacements can use Go's directory index.
func queryGoList(ctx context.Context, req goListRequest) (map[string]*packageMeta, error) {
	args := []string{"list", "-json=" + goListFields, "-e", "-deps"}
	if !req.sourceOnly {
		args = append(args, "-export")
	}
	if !req.SkipCompiled {
		args = append(args, "-compiled")
	}
	args = append(args, "-tags="+wireBuildTags(req.Tags))
	args = append(args, "--")
	args = append(args, req.Patterns...)

	cmd := goCommand(ctx, req, args...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	goListStart := time.Now()
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go list: %w: %s", err, stderr.String())
	}
	goListDuration := time.Since(goListStart)
	dec := json.NewDecoder(&stdout)
	out := make(map[string]*packageMeta)
	var decodeDuration time.Duration
	var canonicalizeDuration time.Duration
	for {
		var meta packageMeta
		decodeStart := time.Now()
		if err := dec.Decode(&meta); err != nil {
			decodeDuration += time.Since(decodeStart)
			if err == io.EOF {
				break
			}
			return nil, err
		}
		decodeDuration += time.Since(decodeStart)
		if meta.ImportPath == "" {
			continue
		}
		canonicalizeStart := time.Now()
		meta.Dir = req.resolvePath(meta.Dir)
		if dir := canonicalLoaderPath(meta.Dir); dir != meta.Dir {
			meta.ImportDir, meta.Dir = meta.Dir, dir
		}
		for i, name := range meta.GoFiles {
			if !filepath.IsAbs(name) {
				meta.GoFiles[i] = filepath.Join(meta.Dir, name)
			}
		}
		for i, name := range meta.CgoFiles {
			if !filepath.IsAbs(name) {
				meta.CgoFiles[i] = filepath.Join(meta.Dir, name)
			}
		}
		for i, name := range meta.CompiledGoFiles {
			if !filepath.IsAbs(name) {
				meta.CompiledGoFiles[i] = filepath.Join(meta.Dir, name)
			}
		}
		if meta.Export != "" && !filepath.IsAbs(meta.Export) {
			meta.Export = filepath.Join(meta.Dir, meta.Export)
		}
		meta.Imports = normalizeImports(meta.Imports, meta.ImportMap)
		canonicalizeDuration += time.Since(canonicalizeStart)
		meta.verifyFiles = req.active.launcher
		copyMeta := meta
		out[meta.ImportPath] = &copyMeta
	}
	if req.Fresh {
		logDuration(ctx, "loader.declarations.golist.wall", goListDuration)
		return out, nil
	}
	logDuration(ctx, "loader.discovery.golist.wall", goListDuration)
	logDuration(ctx, "loader.discovery.decode.wall", decodeDuration)
	logDuration(ctx, "loader.discovery.canonicalize.wall", canonicalizeDuration)
	return out, nil
}
