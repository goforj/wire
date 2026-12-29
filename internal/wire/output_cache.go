package wire

import (
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/tools/go/packages"

	"github.com/goforj/wire/internal/cachepaths"
	"github.com/goforj/wire/internal/cachepolicy"
	"github.com/goforj/wire/internal/loader"
)

const (
	outputCacheVersion    = 5
	outputCacheDirEnv     = cachepaths.OutputCacheDirEnv
	outputCacheEnabledEnv = "WIRE_OUTPUT_CACHE"
)

type outputCacheEntry struct {
	Version      int
	Content      []byte
	Dependencies []dependencyFingerprint
}

type outputCacheCandidate struct {
	path         string
	dependencies []dependencyFingerprint
}

func prepareGenerateOutputCache(ctx context.Context, wd string, env []string, patterns []string, opts *GenerateOptions) (map[string]outputCacheCandidate, []GenerateResult, *loader.DiscoverySnapshot, bool) {
	if !outputCacheEnabled(ctx, wd, env) {
		debugf(ctx, "generate.output_cache=disabled")
		return nil, nil, nil, false
	}
	rootResult, err := loader.New().LoadRootGraph(withLoaderTiming(ctx), loader.RootLoadRequest{
		WD:       wd,
		Env:      env,
		Tags:     opts.Tags,
		Patterns: append([]string(nil), patterns...),
		NeedDeps: true,
		Mode:     effectiveLoaderMode(ctx, wd, env),
	})
	if err != nil || rootResult == nil || len(rootResult.Packages) == 0 {
		if err != nil {
			debugf(ctx, "generate.output_cache=load_root_error")
		} else {
			debugf(ctx, "generate.output_cache=no_roots")
		}
		return nil, nil, nil, false
	}
	candidates := make(map[string]outputCacheCandidate, len(rootResult.Packages))
	results := make([]GenerateResult, 0, len(rootResult.Packages))
	target := loader.EffectiveTarget(ctx, wd, env)
	for _, pkg := range rootResult.Packages {
		outDir, err := detectOutputDir(pkg.GoFiles)
		if err != nil {
			debugf(ctx, "generate.output_cache=bad_output_dir")
			return candidates, nil, rootResult.Discovery, false
		}
		key, files, err := outputCacheKeyForTarget(wd, opts, pkg, target)
		if err != nil {
			debugf(ctx, "generate.output_cache=key_error")
			return candidates, nil, rootResult.Discovery, false
		}
		path, err := outputCachePath(env, key)
		if err != nil {
			debugf(ctx, "generate.output_cache=path_error")
			return candidates, nil, rootResult.Discovery, false
		}
		entry, ok := readOutputCache(path)
		deps, match, err := fingerprintDependencies(files, entry.Dependencies)
		if err != nil {
			debugf(ctx, "generate.output_cache=dependency_error")
			return candidates, nil, rootResult.Discovery, false
		}
		candidates[pkg.PkgPath] = outputCacheCandidate{path: path, dependencies: deps}
		if !ok || !match {
			debugf(ctx, "generate.output_cache=miss")
			return candidates, nil, rootResult.Discovery, false
		}
		// Keep a long editing session from reparsing every file touched since generation.
		if !slices.Equal(entry.Dependencies, deps) {
			entry.Dependencies = deps
			_ = writeOutputCache(path, &entry)
		}
		results = append(results, GenerateResult{
			PkgPath:    pkg.PkgPath,
			OutputPath: filepath.Join(outDir, opts.PrefixOutputFile+"wire_gen.go"),
			Content:    entry.Content,
		})
	}
	debugf(ctx, "generate.output_cache=hit")
	return candidates, results, rootResult.Discovery, len(results) == len(rootResult.Packages)
}

func writeGenerateOutputCache(candidates map[string]outputCacheCandidate, generated []GenerateResult) {
	for _, gen := range generated {
		candidate, ok := candidates[gen.PkgPath]
		if !ok || candidate.path == "" || len(gen.Errs) > 0 || len(gen.Content) == 0 {
			continue
		}
		_ = writeOutputCache(candidate.path, &outputCacheEntry{
			Version:      outputCacheVersion,
			Dependencies: candidate.dependencies,
			Content:      append([]byte(nil), gen.Content...),
		})
	}
}

func outputCacheEnabled(ctx context.Context, wd string, env []string) bool {
	if effectiveLoaderMode(ctx, wd, env) == loader.ModeFallback {
		return false
	}
	if envValue(env, outputCacheEnabledEnv) == "0" {
		return false
	}
	return envValue(env, "WIRE_LOADER_ARTIFACTS") != "0"
}

func outputCachePath(env []string, key string) (string, error) {
	dir, err := outputCacheDir(env)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, key+".gob"), nil
}

func outputCacheDir(env []string) (string, error) {
	return cachepaths.Dir(env, outputCacheDirEnv, "output-cache")
}

// readOutputCache treats missing and obsolete entries as ordinary cache misses.
func readOutputCache(path string) (outputCacheEntry, bool) {
	f, err := os.Open(path)
	if err != nil {
		return outputCacheEntry{}, false
	}
	defer f.Close()
	var entry outputCacheEntry
	if err := gob.NewDecoder(f).Decode(&entry); err != nil {
		return outputCacheEntry{}, false
	}
	if entry.Version != outputCacheVersion {
		return outputCacheEntry{}, false
	}
	return entry, true
}

// writeOutputCache publishes dependency hashes and generated source together because
// concurrent builds may have observed different revisions of the same files.
func writeOutputCache(path string, entry *outputCacheEntry) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".wire-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := gob.NewEncoder(f).Encode(entry); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// generatorIdentity avoids reading a development binary once per package.
var generatorIdentity = sync.OnceValues(func() (string, error) {
	info, _ := debug.ReadBuildInfo()
	if version := generatorVersion(info); version != "" {
		return version, nil
	}
	// Local rebuilds can share a module version even when generated code changes.
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return executableIdentity(path)
})

// generatorVersion returns an empty string when module metadata cannot distinguish local builds.
func generatorVersion(info *debug.BuildInfo) string {
	if info == nil {
		return ""
	}
	version := info.Main.Version
	if version == "" || version == "(devel)" || strings.HasSuffix(version, "+dirty") {
		return ""
	}
	return info.Main.Path + "@" + version
}

// executableIdentity separates unversioned builds without depending on the installation path.
func executableIdentity(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// outputCacheKey bypasses cached output when the running generator cannot be identified.
func outputCacheKey(wd string, opts *GenerateOptions, root *packages.Package) (string, []string, error) {
	return outputCacheKeyForTarget(wd, opts, root, loader.Target{})
}

func outputCacheKeyForTarget(wd string, opts *GenerateOptions, root *packages.Package, target loader.Target) (string, []string, error) {
	identity, err := generatorIdentity()
	if err != nil {
		return "", nil, err
	}
	return outputCacheKeyForGeneratorTarget(wd, opts, root, identity, target)
}

// outputCacheKeyForGenerator fixes dependency order so entries can compare hashes by index.
func outputCacheKeyForGenerator(wd string, opts *GenerateOptions, root *packages.Package, identity string) (string, []string, error) {
	return outputCacheKeyForGeneratorTarget(wd, opts, root, identity, loader.Target{})
}

func outputCacheKeyForGeneratorTarget(wd string, opts *GenerateOptions, root *packages.Package, identity string, target loader.Target) (string, []string, error) {
	var dependencies []string
	sum := sha256.New()
	sum.Write([]byte("wire-output-cache-v" + strconv.Itoa(outputCacheVersion) + "\n"))
	sum.Write([]byte(identity))
	sum.Write([]byte{0})
	sum.Write([]byte("target\x00"))
	sum.Write([]byte(target.GOOS))
	sum.Write([]byte{0})
	sum.Write([]byte(target.GOARCH))
	sum.Write([]byte{0})
	sum.Write([]byte(runtime.Version()))
	sum.Write([]byte{'\n'})
	sum.Write([]byte(cachepolicy.ModeLabel()))
	sum.Write([]byte{'\n'})
	sum.Write([]byte(canonicalWirePath(wd)))
	sum.Write([]byte{'\n'})
	sum.Write(opts.Header)
	sum.Write([]byte{'\n'})
	sum.Write([]byte(opts.Tags))
	sum.Write([]byte{'\n'})
	if opts.GenerateCommand != "" {
		sum.Write([]byte("generate-command\x00"))
		sum.Write([]byte(opts.GenerateCommand))
		sum.Write([]byte{'\x00'})
	}
	sum.Write([]byte(root.PkgPath))
	sum.Write([]byte{'\n'})
	workspace := detectWireModuleRoot(wd)
	useFileContent := cachepolicy.UseFileContent()
	pkgs := reachablePackages(root)
	for _, pkg := range pkgs {
		sum.Write([]byte(pkg.PkgPath))
		sum.Write([]byte{'\n'})
		if isLocalWirePackage(workspace, pkg) {
			files := append([]string(nil), pkg.GoFiles...)
			sort.Strings(files)
			for _, name := range files {
				sum.Write([]byte(name))
				sum.Write([]byte{'\n'})
				if pkg != root {
					dependencies = append(dependencies, name)
				} else if useFileContent {
					if err := writeOutputCacheContentIdentity(sum, name); err != nil {
						return "", nil, err
					}
				} else {
					if err := writeOutputCacheModTimeIdentity(sum, name); err != nil {
						return "", nil, err
					}
				}
			}
			continue
		}
		sum.Write([]byte(pkg.ExportFile))
		sum.Write([]byte{'\n'})
	}
	return hex.EncodeToString(sum.Sum(nil)), dependencies, nil
}

type dependencyFingerprint struct {
	Content      [sha256.Size]byte
	Declarations [sha256.Size]byte
}

// fingerprintDependencies reuses the previous parse only for byte-identical files.
func fingerprintDependencies(files []string, previous []dependencyFingerprint) ([]dependencyFingerprint, bool, error) {
	match := len(files) == len(previous)
	current := make([]dependencyFingerprint, len(files))
	for i, path := range files {
		src, err := os.ReadFile(path)
		if err != nil {
			return nil, false, err
		}
		content := sha256.Sum256(src)
		if i < len(previous) && previous[i].Content == content {
			current[i] = previous[i]
			continue
		}
		declarations, err := dependencyDeclarations(path, src)
		if err != nil {
			return nil, false, err
		}
		current[i] = dependencyFingerprint{Content: content, Declarations: declarations}
		if i >= len(previous) || previous[i].Declarations != declarations {
			match = false
		}
	}
	return current, match, nil
}

// dependencyDeclarations retains provider set expressions and all package-level declarations.
// Only the injector package can contribute function bodies to generated source.
func dependencyDeclarations(path string, src []byte) ([sha256.Size]byte, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	positions := fset.File(file.Pos())
	h := sha256.New()
	start := 0
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		h.Write(src[start : positions.Offset(fn.Body.Lbrace)+1])
		start = positions.Offset(fn.Body.Rbrace)
	}
	h.Write(src[start:])
	return [sha256.Size]byte(h.Sum(nil)), nil
}

func writeOutputCacheModTimeIdentity(sum io.Writer, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	sum.Write([]byte(strconv.FormatInt(info.Size(), 10)))
	sum.Write([]byte{'\n'})
	sum.Write([]byte(strconv.FormatInt(info.ModTime().UnixNano(), 10)))
	sum.Write([]byte{'\n'})
	return nil
}

func writeOutputCacheContentIdentity(sum io.Writer, path string) error {
	src, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	fileSum := sha256.Sum256(src)
	sum.Write([]byte(hex.EncodeToString(fileSum[:])))
	sum.Write([]byte{'\n'})
	return nil
}

func reachablePackages(root *packages.Package) []*packages.Package {
	seen := map[string]bool{}
	var out []*packages.Package
	var walk func(*packages.Package)
	walk = func(pkg *packages.Package) {
		if pkg == nil || seen[pkg.PkgPath] {
			return
		}
		seen[pkg.PkgPath] = true
		out = append(out, pkg)
		paths := make([]string, 0, len(pkg.Imports))
		for path := range pkg.Imports {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		for _, path := range paths {
			walk(pkg.Imports[path])
		}
	}
	walk(root)
	sort.Slice(out, func(i, j int) bool { return out[i].PkgPath < out[j].PkgPath })
	return out
}

// isLocalWirePackage includes sibling workspace modules and filesystem replacements whose sources can change independently of cached export paths.
func isLocalWirePackage(workspace string, pkg *packages.Package) bool {
	if pkg == nil || len(pkg.GoFiles) == 0 {
		return false
	}
	if mod := pkg.Module; mod != nil {
		if mod.Main && mod.Dir != "" {
			workspace = mod.Dir
		} else if mod.Replace != nil && mod.Replace.Version == "" && mod.Replace.Dir != "" {
			workspace = mod.Replace.Dir
		}
	}
	dir := filepath.Dir(pkg.GoFiles[0])
	dir = canonicalWirePath(dir)
	workspace = canonicalWirePath(workspace)
	if dir == workspace {
		return true
	}
	return len(dir) > len(workspace) && dir[:len(workspace)] == workspace && dir[len(workspace)] == filepath.Separator
}

func detectWireModuleRoot(start string) string {
	start = canonicalWirePath(start)
	for dir := start; dir != "" && dir != "." && dir != string(filepath.Separator); dir = filepath.Dir(dir) {
		if info, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil && !info.IsDir() {
			return dir
		}
		next := filepath.Dir(dir)
		if next == dir {
			break
		}
	}
	return start
}

func canonicalWirePath(path string) string {
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	return path
}

func envValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		name, value, ok := strings.Cut(env[i], "=")
		if ok && name == key {
			return value
		}
	}
	return ""
}
