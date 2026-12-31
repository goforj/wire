package loader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/goforj/wire/internal/cachepaths"
	"github.com/goforj/wire/internal/cachepolicy"
)

// CachedRequest keeps one validated package selection per request. The caller
// owns the result type, so the loader need not import the generator.
type CachedRequest[T any] struct {
	path     string
	reused   bool
	snapshot DiscoverySnapshot
	inputs   discoveryInputs
	Results  []T
}

type checkedSource struct {
	data   []byte
	digest string
}

// Discovery supplies the packages needed to regenerate or report diagnostics.
func (c *CachedRequest[T]) Discovery() *DiscoverySnapshot {
	c.snapshot.cacheTypes = c.path != ""
	c.snapshot.goarch = c.inputs.GOARCH
	c.snapshot.sameGoVersion = c.inputs.SameGoVersion
	if c.snapshot.cacheTypes && c.snapshot.sources == nil {
		c.snapshot.sources = make(map[string]checkedSource, len(c.inputs.Files))
		for _, f := range c.inputs.Files {
			if f.Role != ignored {
				c.snapshot.sources[f.Path] = checkedSource{data: f.source, digest: f.Content}
			}
		}
	}
	return &c.snapshot
}

// readSource verifies a deferred read against the original fingerprint. A
// save during generation can be used now, but must never survive an undo.
func (d *DiscoverySnapshot) readSource(path string) ([]byte, error) {
	if d == nil {
		return os.ReadFile(path)
	}
	f, tracked := d.sources[path]
	if f.data != nil {
		return f.data, nil
	}
	src, err := os.ReadFile(path)
	if tracked && err == nil {
		if digest := sha256.Sum256(src); string(digest[:]) != f.digest {
			d.stale.Store(true)
		}
	}
	return src, err
}

// DiscoverGeneration includes every matched package, even those with no injectors.
func DiscoverGeneration[T any](ctx context.Context, req PackageLoadRequest, generator string, options any) (*CachedRequest[T], error) {
	sourceOnly := ModeFromEnv(req.Env) == ModeAuto
	cache, err := discover[T](ctx, goListRequest{
		WD: req.WD, Env: req.Env, Tags: req.Tags, Patterns: req.Patterns,
		SkipCompiled: true, sourceOnly: sourceOnly,
	}, generator, options)
	if err == nil {
		cache.snapshot.sourceOnly = sourceOnly
	}
	return cache, err
}

// discover asks Go for a new selection only when the inputs that determine
// package membership or imports have changed.
func discover[T any](ctx context.Context, req goListRequest, generator string, options any) (*CachedRequest[T], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	start := time.Now()
	wd, err := filepath.Abs(req.WD)
	if err != nil {
		return nil, err
	}
	req.WD = wd
	path, tool := requestCachePath(req, generator, options)
	c := readRequest[T](path)
	var launcher goSDK
	if c.usesLauncher(tool) {
		launcher = launcherSDK(ctx, req)
		if launcher.GOROOT == "" {
			path = ""
		}
	} else {
		req.toolRoots = tool.roots
	}
	logTiming(ctx, "loader.discovery.cache_read.wall", start)
	if c != nil && c.inputs.Launcher == launcher {
		c.reused = true
		logDuration(ctx, "loader.discovery.golist.wall", 0)
		return c, nil
	}
	// A replacement or workspace edit can change which files will be
	// discovered. Record the configuration before asking Go to choose.
	var before discoveryInputs
	if path != "" && !before.captureConfig(req, map[string]bool{detectModuleRoot(req.WD): true}) {
		path = ""
	}
	for range 2 {
		since := time.Now()
		selection := req
		if path != "" && req.sourceOnly {
			selection.Env = before.targetEnv(req.Env)
		}
		meta, buildContext, err := listPackages(ctx, selection)
		if err != nil {
			return nil, err
		}
		c = &CachedRequest[T]{}
		c.snapshot.meta = meta
		if path == "" {
			return c, nil
		}
		// An uncacheable selection still needs its original type sizes.
		c.inputs.GOARCH = before.GOARCH
		start = time.Now()
		inputs, ok := captureInputs(req, meta)
		logTiming(ctx, "loader.discovery.cache_build.wall", start)
		if !ok {
			return c, nil
		}
		// On a suspected edit, bracket a second listing with the full set of
		// input hashes. If those also change, leave this request uncached.
		if !launcher.matches(buildContext) || !inputs.matchesModules(ctx, selection, meta) ||
			before.validate() != unchanged ||
			inputs.selectionChanged(ctx, selection, buildContext, since, before.Config) {
			before = inputs
			continue
		}
		// Local selection requires the project and Wire to use the same Go
		// version. A validated repeat can reuse that fact on a type error.
		inputs.SameGoVersion = buildContext != nil
		// A switch during discovery must not be saved under either version.
		if launcher.GOROOT != "" && launcherSDK(ctx, req) != launcher {
			return c, nil
		}
		inputs.Launcher = launcher
		c.inputs, c.path = inputs, path
		break
	}
	return c, nil
}

// targetEnv pins the target for Go's selection, including on retry. A
// temporary GOENV edit can change only a dependency's platform files,
// leaving every local file and the final configuration unchanged.
func (in *discoveryInputs) targetEnv(env []string) []string {
	if len(env) == 0 {
		env = os.Environ()
	}
	env = append(slices.Clip(env), "GOOS="+in.goos, "GOARCH="+in.GOARCH)
	if in.cgoEnabled != "" {
		env = append(env, "CGO_ENABLED="+in.cgoEnabled)
	}
	return env
}

// goTool identifies the command on PATH and the SDKs that can supply
// its defaults. Unknown layouts require a query before cache reuse.
type goTool struct {
	path  string
	roots []string
}

// usesLauncher inspects the executable only on a miss. The request key
// already accounts for changes in the executable and its SDK directories.
func (c *CachedRequest[T]) usesLauncher(tool goTool) bool {
	if c != nil {
		return c.inputs.Launcher.GOROOT != ""
	}
	if tool.path == "" {
		return false
	}
	if len(tool.roots) == 0 {
		return true
	}
	info, err := buildinfo.ReadFile(tool.path)
	return err != nil || info.Path != "cmd/go"
}

// goToolRoots keeps ordinary links fast. A linked bin/go can use either
// installation's defaults. Let Go resolve loose copies and cross-installs
// that can find a different SDK one directory higher.
func goToolRoots(tool, resolved string) []string {
	root := filepath.Dir(filepath.Dir(tool))
	sdk := filepath.Dir(filepath.Dir(resolved))
	if filepath.Base(filepath.Dir(tool)) != "bin" || !hasGoTools(sdk) {
		return nil
	}
	if root != sdk {
		if hasGoTools(root) {
			return []string{root, sdk}
		}
		if hasGoTools(filepath.Dir(root)) {
			return nil
		}
	}
	return []string{sdk}
}

// hasGoTools uses the same directory marker as cmd/go's GOROOT search.
func hasGoTools(root string) bool {
	dir, err := os.Stat(filepath.Join(root, "pkg", "tool"))
	return err == nil && dir.IsDir()
}

// launcherSDK checks the current project because a launcher can stay
// in place across upgrades. An incomplete reply disables cache reuse.
func launcherSDK(ctx context.Context, req goListRequest) goSDK {
	defer logTiming(ctx, "loader.discovery.launcher.wall", time.Now())
	out, err := goCommand(ctx, req, "env", "-json", "GOVERSION", "GOROOT").Output()
	var sdk goSDK
	if err != nil || json.Unmarshal(out, &sdk) != nil || sdk.GOVERSION == "" || sdk.GOROOT == "" {
		return goSDK{}
	}
	return sdk
}

// requestCachePath includes the current SDK roots. Adding or removing a
// pkg/tool directory can switch SDKs without changing the executable.
func requestCachePath(req goListRequest, generator string, options any) (string, goTool) {
	dirEnv, subdir := cachepaths.DiscoveryCacheDirEnv, "discovery-cache"
	if generator != "" {
		dirEnv, subdir = cachepaths.OutputCacheDirEnv, "output-cache"
	}
	dir, err := cachepaths.Dir(req.Env, dirEnv, subdir)
	if err != nil {
		return "", goTool{}
	}
	build := buildEnvironment(req.Env)
	if indirectFlags(build["GOFLAGS"]) {
		return "", goTool{}
	}
	// A package manager can replace Go or retarget a symlink without
	// changing PATH. Its release tags determine which files are active.
	tool, err := exec.LookPath("go")
	if err != nil {
		return "", goTool{}
	}
	resolved := canonicalLoaderPath(tool)
	info, err := os.Stat(resolved)
	if err != nil {
		return "", goTool{}
	}
	roots := goToolRoots(tool, resolved)
	data, err := json.Marshal([]any{
		"wire-request-v20", generator, options, cachepolicy.ModeLabel(),
		tool, resolved, roots, info.Size(), info.ModTime().UnixNano(),
		runtime.Version(), runtime.GOOS, runtime.GOARCH, build,
		canonicalLoaderPath(req.WD), req.Tags, req.Patterns, req.SkipCompiled, req.sourceOnly,
	})
	if err != nil {
		return "", goTool{}
	}
	digest := sha256.Sum256(data)
	return filepath.Join(dir, hex.EncodeToString(digest[:])+".gob"), goTool{path: tool, roots: roots}
}

// indirectFlags identifies build inputs outside the listed source directories.
func indirectFlags(flags string) bool {
	for _, flag := range []string{"-overlay", "-modfile", "-pkgdir", "-toolexec"} {
		if strings.Contains(flags, flag) {
			return true
		}
	}
	return false
}

// buildEnvironment follows Go's last-value-wins rule even when a target is
// explicitly set to the host default, overriding a value in GOENV.
func buildEnvironment(env []string) map[string]string {
	if len(env) == 0 {
		env = os.Environ()
	}
	build := map[string]string{}
	for _, item := range env {
		key, value, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		switch key {
		case "PATH", "CC", "CXX", "HOME", "XDG_CONFIG_HOME", "APPDATA", "USERPROFILE",
			ModeEnvVar, cachepaths.DiscoveryCacheDirEnv:
			build[key] = value
		default:
			if strings.HasPrefix(key, "GO") || strings.HasPrefix(key, "CGO_") {
				build[key] = value
			}
		}
	}
	return build
}

// readRequest checks the entire file for corruption but leaves the package
// graph encoded on an unchanged hit. Nil results still require checking the injector.
func readRequest[T any](path string) *CachedRequest[T] {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) <= sha256.Size {
		return nil
	}
	payload := data[:len(data)-sha256.Size]
	digest := sha256.Sum256(payload)
	if !bytes.Equal(data[len(payload):], digest[:]) {
		return nil
	}
	c := &CachedRequest[T]{path: path}
	dec := gob.NewDecoder(bytes.NewReader(payload))
	if dec.Decode(&c.inputs) != nil {
		return nil
	}
	state := c.inputs.validate()
	if state == rediscover || dec.Decode(&c.Results) != nil {
		return nil
	}
	if state == unchanged && len(c.Results) > 0 {
		return c
	}
	if dec.Decode(&c.snapshot.meta) != nil || len(c.snapshot.meta) == 0 {
		return nil
	}
	if dec.Decode(&c.snapshot.localTypes) != nil {
		return nil
	}
	c.inputs.markChanges(c.snapshot.meta)
	switch state {
	case checkImports:
		if !c.sameImports() {
			return nil
		}
		fallthrough
	case regenerate:
		c.Results = nil
	case refresh:
		_ = c.Store(c.Results)
	}
	return c
}

// ExpectOutput records the file Generate may write after the snapshot is
// stored. A diff can leave it absent, so both states must remain valid.
func (c *CachedRequest[T]) ExpectOutput(path string, content []byte) {
	dir, name := filepath.Dir(path), filepath.Base(path)
	for i := range c.inputs.Dirs {
		d := &c.inputs.Dirs[i]
		if d.Path != dir {
			continue
		}
		if idx := slices.Index(d.Entries, name); idx >= 0 {
			// An existing injector can be absent after a clean. Its old bytes also
			// remain valid after a diff until generation replaces them.
			i := slices.IndexFunc(c.inputs.Files, func(f sourceInput) bool { return f.Path == path && f.Role == ignored })
			if i < 0 || len(c.inputs.Files[i].Content) != sha256.Size {
				return
			}
			d.Observed = hex.EncodeToString([]byte(c.inputs.Files[i].Content))
			c.inputs.Files = slices.Delete(c.inputs.Files, i, i+1)
			d.Entries = slices.Delete(d.Entries, idx, idx+1)
		}
		digest := sha256.Sum256(content)
		d.Output, d.Expected = name, hex.EncodeToString(digest[:])
		return
	}
}

// Store preserves successful output if an edit breaks the injector.
func (c *CachedRequest[T]) Store(results []T) error {
	return c.store(results, len(results) == 0 && c.snapshot.sourceOnly)
}

// store publishes one consistent selection. Only a failed generation needs
// to preserve a previous result. Check and show always store types alone.
func (c *CachedRequest[T]) store(results []T, importsOnly bool) error {
	if c.path == "" || c.snapshot.stale.Load() || importsOnly && c.reused {
		return nil
	}
	if c.snapshot.typesUpdated {
		// Only a replacement bundle incorporates the edits. Refreshing file
		// fingerprints alone must never revive a previously invalidated type.
		for i := range c.inputs.Files {
			c.inputs.Files[i].Changed = false
		}
	}
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".wire-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	sum := sha256.New()
	enc := gob.NewEncoder(io.MultiWriter(f, sum))
	for _, record := range []any{c.inputs, results, c.snapshot.meta, c.snapshot.localTypes} {
		if err := enc.Encode(record); err != nil {
			f.Close()
			return err
		}
	}
	if _, err := f.Write(sum.Sum(nil)); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if importsOnly {
		// A repair may have finished since discovery. Link only if the
		// destination is still absent so a late error cannot evict it.
		err := os.Link(f.Name(), c.path)
		if os.IsExist(err) {
			return nil
		}
		return err
	}
	return os.Rename(f.Name(), c.path)
}
