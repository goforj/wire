package wire

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/goforj/wire/internal/loader"
)

// outputCacheEnabled keeps explicit fallback runs independent of cached generation.
func outputCacheEnabled(env []string) bool {
	return loader.ModeFromEnv(env) != loader.ModeFallback && envValue(env, "WIRE_OUTPUT_CACHE") != "0" && envValue(env, "WIRE_LOADER_ARTIFACTS") != "0"
}

// prepareGenerateOutputCache uses one key for the entire request, including
// wildcard packages that produce no file. An edit replaces the previous entry.
func prepareGenerateOutputCache(ctx context.Context, wd string, env, patterns []string, opts *GenerateOptions) *loader.CachedRequest[GenerateResult] {
	if !outputCacheEnabled(env) {
		debugf(ctx, "generate.output_cache=disabled")
		return nil
	}
	identity, err := generatorIdentity()
	if err != nil {
		return nil
	}
	req := loader.PackageLoadRequest{WD: wd, Env: env, Tags: opts.Tags, Patterns: patterns}
	cache, err := loader.DiscoverGeneration[GenerateResult](withLoaderTiming(ctx), req, identity, opts)
	if err != nil {
		debugf(ctx, "generate.output_cache=load_root_error")
		return nil
	}
	if len(cache.Results) > 0 {
		debugf(ctx, "generate.output_cache=hit")
	} else {
		debugf(ctx, "generate.output_cache=miss")
	}
	return cache
}

// cacheGeneration never publishes a partial result. One missing package would
// otherwise make a warm wildcard request silently skip diagnostics.
func cacheGeneration(ctx context.Context, cache *loader.CachedRequest[GenerateResult], opts *GenerateOptions, results []GenerateResult) {
	if cache == nil || ctx.Err() != nil {
		return
	}
	if !completeInjectors(results) {
		results = nil
	} else if len(opts.Header) == 0 && !strings.ContainsAny(opts.Tags, "\r\n") {
		// A custom preamble could override the generated !wireinject constraint.
		for _, result := range results {
			if len(result.Content) != 0 {
				cache.ExpectOutput(result.OutputPath, result.Content)
			}
		}
	}
	if err := cache.Store(results); err != nil {
		debugf(ctx, "generate.output_cache.write_error=%q", err)
	}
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

// envValue follows Go's last-value-wins rule for duplicate settings.
func envValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		name, value, ok := strings.Cut(env[i], "=")
		if ok && name == key {
			return value
		}
	}
	return ""
}
