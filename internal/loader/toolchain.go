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
	"go/ast"
	"go/version"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"

	"golang.org/x/mod/semver"
	"golang.org/x/tools/go/packages"
)

// projectGo separates the toolchain that selects the project's sources
// from the host that needs to run a rebuilt Wire binary.
type projectGo struct {
	GOVERSION, GOOS, GOARCH, GOHOSTOS, GOHOSTARCH string
	GOFLAGS, GO111MODULE                          string
}

// projectToolchain shares a lazy query between dependency workers. Matching
// release tags and successful checks need no additional Go command.
func projectToolchain(ctx context.Context, r PackageLoadRequest) func() projectGo {
	req := goListRequest{WD: r.WD, Env: r.Env}
	return sync.OnceValue(func() projectGo {
		out, err := goCommand(ctx, req, "env", "-json", "GOVERSION", "GOOS", "GOARCH", "GOHOSTOS", "GOHOSTARCH", "GOFLAGS", "GO111MODULE").Output()
		var env projectGo
		if err != nil || json.Unmarshal(out, &env) != nil {
			return projectGo{}
		}
		return env
	})
}

// applyReleaseTags lets Go select files with a newer release tag when the
// embedded checker still understands their source. Never waive a tag that the
// project's toolchain cannot satisfy.
func (l *customTypedGraphLoader) applyReleaseTags(files []*ast.File) {
	for _, file := range files {
		if file.GoVersion == "" || version.Compare(file.GoVersion, runtime.Version()) <= 0 {
			continue
		}
		if version.Compare(file.GoVersion, l.activeGo().GOVERSION) <= 0 {
			// Clearing the tag would put the file back under the module's
			// older language rules, rejecting features this checker supports.
			file.GoVersion = version.Lang(runtime.Version())
		}
	}
}

// addRebuildHint preserves every source location and shows the command once
// even when a wildcard selects multiple packages with errors.
func (l *customTypedGraphLoader) addRebuildHint(roots []*packages.Package) {
	for _, root := range roots {
		for i := range root.Errors {
			issue := &root.Errors[i]
			if issue.Kind != packages.ParseError && issue.Kind != packages.TypeError {
				continue
			}
			if hint := rebuildHint(l.discovery, l.activeGo); hint != "" {
				issue.Msg += "\n" + hint
			}
			return
		}
	}
}

// rebuildHint distinguishes the checker linked into Wire from the Go command
// selected by the project. Patch releases share a language version.
func rebuildHint(discovery *DiscoverySnapshot, activeGo func() projectGo) string {
	if discovery != nil && discovery.sameGoVersion {
		return ""
	}
	active := activeGo()
	if version.Compare(version.Lang(active.GOVERSION), version.Lang(runtime.Version())) <= 0 {
		return ""
	}
	info, _ := debug.ReadBuildInfo()
	return active.rebuildMessage(runtime.Version(), info)
}

// GeneratorVersion returns an empty string when the module version cannot
// identify the running generator for cache reuse or a versioned reinstall.
func GeneratorVersion(info *debug.BuildInfo) string {
	if info == nil || info.Main.Replace != nil || !semver.IsValid(info.Main.Version) || strings.HasSuffix(info.Main.Version, "+dirty") {
		return ""
	}
	for _, dep := range info.Deps {
		if dep.Replace != nil {
			return ""
		}
	}
	return info.Main.Version
}

// rebuildMessage pins the installed release so rebuilding Wire with a newer
// compiler cannot silently change which generator the project uses.
func (g projectGo) rebuildMessage(built string, info *debug.BuildInfo) string {
	msg := fmt.Sprintf("Wire was built with %s. This project uses %s.\nFor newer Go syntax, rebuild Wire with the project's toolchain.", built, g.GOVERSION)
	const module = "github.com/goforj/wire"
	release := GeneratorVersion(info)
	if release == "" || info.Path != module+"/cmd/wire" || info.Main.Path != module || strings.Contains(g.GOVERSION, "-") {
		return msg
	}
	env := []string{"GOTOOLCHAIN=" + g.GOVERSION}
	// A versioned install needs module resolution outside the project's
	// vendor directory, alternate module file or GOPATH.
	if strings.Contains(g.GOFLAGS, "-mod=vendor") || strings.Contains(g.GOFLAGS, "-modfile") {
		env = append(env, "GOFLAGS=-mod=readonly")
	}
	if g.GO111MODULE == "off" {
		env = append(env, "GO111MODULE=on")
	}
	if g.GOOS != g.GOHOSTOS || g.GOARCH != g.GOHOSTARCH {
		env = append(env, "GOOS="+g.GOHOSTOS, "GOARCH="+g.GOHOSTARCH)
	}
	install := "go install " + info.Path + "@" + release
	if runtime.GOOS == "windows" {
		return msg + "\n" + `cmd /c "set ` + strings.Join(env, "&& set ") + "&& " + install + `"`
	}
	return msg + "\n" + strings.Join(env, " ") + " " + install
}
