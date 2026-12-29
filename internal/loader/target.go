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
	"encoding/json"
	"fmt"
	"go/types"
	goversion "go/version"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// Target is the effective build target selected for a loader request.
type Target struct {
	GOOS   string
	GOARCH string
}

// EffectiveTarget resolves the target the go command would use for wd and env,
// including settings from GOENV. It falls back to explicit environment values
// or the host defaults if the go command cannot be queried.
func EffectiveTarget(ctx context.Context, wd string, env []string) Target {
	if target, ok := explicitTarget(env); ok {
		return target
	}
	if target, err := goEnvTarget(ctx, wd, env); err == nil {
		return target
	}
	return targetFromEnv(env)
}

func explicitTarget(env []string) (Target, bool) {
	goos := envValue(env, "GOOS")
	goarch := envValue(env, "GOARCH")
	if goos == "" || goarch == "" {
		return Target{}, false
	}
	return Target{GOOS: goos, GOARCH: goarch}, true
}

func goEnvTarget(ctx context.Context, wd string, env []string) (Target, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOOS", "GOARCH")
	if wd != "" {
		cmd.Dir = wd
	}
	if len(env) > 0 {
		cmd.Env = env
	} else {
		cmd.Env = os.Environ()
	}
	out, err := cmd.Output()
	if err != nil {
		return Target{}, fmt.Errorf("go env GOOS GOARCH: %w", err)
	}
	var result struct {
		GOOS   string
		GOARCH string
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return Target{}, fmt.Errorf("decode go env GOOS GOARCH: %w", err)
	}
	if result.GOOS == "" || result.GOARCH == "" {
		return Target{}, fmt.Errorf("go env returned an empty target")
	}
	return Target{GOOS: result.GOOS, GOARCH: result.GOARCH}, nil
}

func targetFromEnv(env []string) Target {
	goos := envValue(env, "GOOS")
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := envValue(env, "GOARCH")
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return Target{GOOS: goos, GOARCH: goarch}
}

func sizesForTarget(target Target) types.Sizes {
	if sizes := types.SizesFor("gc", target.GOARCH); sizes != nil {
		return sizes
	}
	return types.SizesFor("gc", runtime.GOARCH)
}

// typeSizesForEnv returns sizes for explicit environment values without
// consulting GOENV. It is retained for callers that only have an environment.
func typeSizesForEnv(env []string) types.Sizes {
	return sizesForTarget(targetFromEnv(env))
}

func checkerGoVersion() string {
	value := runtime.Version()
	if goversion.IsValid(value) {
		return value
	}
	if strings.HasPrefix(value, "devel ") {
		fields := strings.Fields(value)
		if len(fields) > 1 && goversion.IsValid(fields[1]) {
			return fields[1]
		}
	}
	return ""
}

// typeGoVersionForMeta returns the module's Go language version when the
// embedded go/types checker supports it. A newer declared version is omitted so
// an older Wire binary can still analyze source the checker understands.
func typeGoVersionForMeta(meta *packageMeta) string {
	return typeGoVersionForChecker(meta, checkerGoVersion())
}

func typeGoVersionForChecker(meta *packageMeta, checkerVersion string) string {
	if meta == nil || meta.Module == nil {
		return ""
	}
	version := strings.TrimSpace(meta.Module.GoVersion)
	if version == "" {
		return ""
	}
	if !strings.HasPrefix(version, "go") {
		version = "go" + version
	}
	if !goversion.IsValid(version) {
		return ""
	}
	if checkerVersion != "" && goversion.Compare(version, checkerVersion) > 0 {
		return ""
	}
	return version
}
