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
	"cmp"
	"context"
	"go/version"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

// goFlagSpace matches the four separators Go accepts in quoted argument lists.
const goFlagSpace = " \t\r\n"

// hasOverlay recognizes Go's whole-argument quotes and last flag wins rule.
// A path containing "-overlay" in another flag must not disable generation.
func hasOverlay(flags string) bool {
	var enabled bool
	for flags != "" {
		flags = strings.TrimLeft(flags, goFlagSpace)
		if flags == "" {
			break
		}
		var arg string
		if flags[0] == '\'' || flags[0] == '"' {
			arg, flags, _ = strings.Cut(flags[1:], flags[:1])
		} else if i := strings.IndexAny(flags, goFlagSpace); i >= 0 {
			arg, flags = flags[:i], flags[i:]
		} else {
			arg, flags = flags, ""
		}
		name, value, _ := strings.Cut(arg, "=")
		if name == "-overlay" || name == "--overlay" {
			enabled = value != ""
		}
	}
	return enabled
}

// goEnvFile keeps type sizes and cached file selection tied to the same Go
// settings. UserConfigDir reads the process environment. When an embedded
// caller changes the defaults, let Go resolve them without reusing a snapshot.
func goEnvFile(env []string) (string, bool) {
	if path := envValue(env, "GOENV"); path != "" {
		return path, path == "off" || filepath.IsAbs(path)
	}
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "APPDATA"} {
		if envValue(env, key) != os.Getenv(key) {
			return "", false
		}
	}
	dir, err := os.UserConfigDir()
	return filepath.Join(dir, "go", "env"), err == nil
}

// workspaceDir follows os.Getwd in the Go command. On Unix, PWD can
// name a symlink to the checkout with a different go.work above it.
func (req goListRequest) workspaceDir() string {
	if runtime.GOOS == "windows" || runtime.GOOS == "plan9" {
		return req.WD
	}
	if pwd := envValue(req.Env, "PWD"); filepath.IsAbs(pwd) && sameDirectory(pwd, req.WD) {
		return pwd
	}
	return canonicalLoaderPath(req.WD)
}

// captureConfig includes local replacements, the active workspace, and
// absent files that would change Go's search if they were created.
func (in *discoveryInputs) captureConfig(req goListRequest, modules map[string]bool) bool {
	config := map[string]string{}
	in.Config = config
	for dir := range modules {
		config[filepath.Join(dir, "go.mod")] = ""
		config[filepath.Join(dir, "vendor", "modules.txt")] = ""
	}
	// A new module between a provider and its module root can make an
	// existing import disappear without any change in the provider directory.
	for _, dir := range in.Dirs {
		for parent := filepath.Dir(dir.Path); !modules[dir.Path] && !modules[parent]; parent = filepath.Dir(parent) {
			mod := filepath.Join(parent, "go.mod")
			if _, seen := config[mod]; seen || parent == filepath.Dir(parent) {
				break
			}
			config[mod] = ""
		}
	}
	req.Env = req.commandEnv()
	wd := req.workspaceDir()
	work := envValue(req.Env, "GOWORK")
	if work == "" || work == "auto" {
		for dir := wd; ; dir = filepath.Dir(dir) {
			work = filepath.Join(dir, "go.work")
			config[work] = ""
			if _, err := os.Stat(work); err == nil || dir == filepath.Dir(dir) {
				break
			}
		}
	}
	// A launcher can select a workspace outside the normal search path.
	if !in.captureWorkspace(cmp.Or(req.active.GOWORK, work), wd) {
		return false
	}
	for path := range config {
		digest, ok := configDigest(path)
		if !ok {
			return false
		}
		config[path] = digest
	}
	return in.captureTarget(req)
}

// captureTarget watches configuration files that could change the next
// toolchain selection. Go resolves the target itself in queryGoEnv.
func (in *discoveryInputs) captureTarget(req goListRequest) bool {
	env := req.Env
	path, ok := goEnvFile(env)
	if !ok {
		return false
	}
	var savedRoot string
	if path != "off" {
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return false
		}
		in.Config[path] = ""
		if err == nil {
			in.Config[path] = contentDigest(data)
		}
		for line := range strings.Lines(string(data)) {
			// Indirect workspace and flag files require Go's own resolution.
			if strings.HasPrefix(line, "GOWORK=") || strings.HasPrefix(line, "GOFLAGS=") && indirectFlags(line) {
				return false
			}
			if root, ok := strings.CutPrefix(line, "GOROOT="); ok {
				savedRoot = strings.TrimRight(root, "\r\n")
			}
		}
	}
	// Go can read one SDK's defaults before GOTOOLCHAIN selects another.
	roots := req.toolRoots
	if root := cmp.Or(savedRoot, envValue(env, "GOROOT")); root != "" {
		roots = []string{root}
	}
	if root := req.active.GOROOT; root != "" {
		// Two installations can have identical default settings.
		in.trackLink(root, canonicalLoaderPath(root))
		if !slices.Contains(roots, root) {
			roots = append(slices.Clip(roots), root)
		}
	}
	for _, root := range roots {
		defaults := filepath.Join(req.resolvePath(root), "go.env")
		digest, ok := configDigest(defaults)
		if !ok {
			return false
		}
		in.Config[defaults] = digest
	}
	in.GOARCH = req.active.GOARCH
	return true
}

// captureWorkspace includes modules outside the import graph because their
// requirements and replacements can change which version Go selects.
func (in *discoveryInputs) captureWorkspace(work, wd string) bool {
	in.mainModules = make(map[string]*goListModule)
	in.replacements = make(map[module.Version]module.Version)
	if work == "off" {
		return in.captureMainModule(detectModuleRoot(wd), true)
	}
	in.Config[work] = ""
	data, err := os.ReadFile(work)
	if err != nil {
		return os.IsNotExist(err) && in.captureMainModule(detectModuleRoot(wd), true)
	}
	file, err := modfile.ParseWork(work, data, nil)
	if err != nil {
		return false
	}
	root := filepath.Dir(work)
	in.Config[work+".sum"] = ""
	in.Config[filepath.Join(root, "vendor", "modules.txt")] = ""
	for _, use := range file.Use {
		dir := use.Path
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
		if !in.captureMainModule(dir, false) {
			return false
		}
	}
	// A wildcard in go.work supersedes even a version-specific go.mod entry.
	for _, r := range file.Replace {
		if r.Old.Version == "" {
			maps.DeleteFunc(in.replacements, func(v, _ module.Version) bool { return v.Path == r.Old.Path })
		}
	}
	in.captureReplacements(root, file.Replace)
	return true
}

// captureMainModule includes local replacements before Go selects their
// packages. A replacement can change the version of a transitive dependency.
func (in *discoveryInputs) captureMainModule(dir string, standalone bool) bool {
	path := filepath.Join(dir, "go.mod")
	in.Config[path] = ""
	in.Config[filepath.Join(dir, "go.sum")] = ""
	data, err := os.ReadFile(path)
	if err != nil {
		return os.IsNotExist(err)
	}
	file, err := modfile.Parse(path, data, nil)
	if err != nil {
		return false
	}
	if file.Module != nil {
		in.mainModules[file.Module.Mod.Path] = mainModule(dir, file)
	}
	// Only a standalone, pruned graph records the imported versions directly.
	if standalone && file.Go != nil && version.Compare("go"+file.Go.Version, "go1.17") >= 0 {
		in.standalone = file
	}
	in.captureReplacements(dir, file.Replace)
	return true
}

// captureReplacements resolves local paths from the file declaring them.
// In workspaces Go can report the same path relative to a different root.
func (in *discoveryInputs) captureReplacements(root string, replacements []*modfile.Replace) {
	for _, r := range replacements {
		target := r.New
		if target.Version == "" {
			target.Path = filepath.Clean(target.Path)
			if !filepath.IsAbs(target.Path) {
				target.Path = filepath.Join(root, target.Path)
			}
			in.Config[filepath.Join(target.Path, "go.mod")] = ""
		}
		in.replacements[r.Old] = target
	}
}

// captureAlternatives watches the other local directories that could supply
// an import. If one already exists, leave its module boundaries to Go.
func (in *discoveryInputs) captureAlternatives(meta map[string]*packageMeta) bool {
	track := func(mod, root string) bool {
		for path, pkg := range meta {
			if !hasModulePrefix(path, mod) || pkg.Module != nil && pkg.Module.Path == mod {
				continue
			}
			dir := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(path, mod)))
			// A nested workspace member or replacement can occupy this
			// exact directory. We already track its go.mod and source files.
			if dir == pkg.Dir && localSourceModule(pkg.Module) != nil {
				continue
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				return false
			}
			in.Absent = append(in.Absent, dir)
		}
		return true
	}
	for mod, main := range in.mainModules {
		if !track(mod, main.Dir) {
			return false
		}
	}
	for mod, target := range in.replacements {
		if target.Version == "" && !track(mod.Path, target.Path) {
			return false
		}
	}
	return true
}

// configDigest distinguishes absent files from empty files. A replacement can
// change without affecting the length or timestamp of a module file.
func configDigest(path string) (string, bool) {
	digest, err := hashFileContent(path)
	// Go can switch to vendor mode before modules.txt is written.
	if os.IsNotExist(err) && filepath.Base(path) == "modules.txt" {
		_, dirErr := os.Stat(filepath.Dir(path))
		if dirErr == nil {
			return "vendor without manifest", true
		}
		return "", os.IsNotExist(dirErr)
	}
	return digest, err == nil || os.IsNotExist(err)
}

// matchesModules catches a module switch undone before Wire fingerprints
// the configuration. Ask Go only about versions the manifests cannot confirm.
func (in *discoveryInputs) matchesModules(ctx context.Context, req goListRequest, meta map[string]*packageMeta) bool {
	selected := make(map[string]*goListModule)
	for _, pkg := range meta {
		if m := pkg.Module; m != nil {
			selected[m.Path] = m
			continue
		}
		// Match the SDK used for go list even if a version manager
		// has already switched a directory link back to its old target.
		want := filepath.Join(req.active.GOROOT, "src", pkg.ImportPath)
		if (pkg.ImportDir != "" && pkg.ImportDir != want) || !sameDirectory(pkg.Dir, want) {
			return false
		}
	}
	unresolved := make(map[string]string)
	for _, m := range selected {
		if main := in.mainModules[m.Path]; m.Main || main != nil {
			if !m.matchesMain(main) {
				return false
			}
			continue
		}
		if !in.replacementMatches(m) || !in.replacementRequirementsMatch(m, selected) {
			return false
		}
		unresolved[m.Path] = m.Version
	}
	// Exclusions can override a requirement even when its version matches.
	if main := in.standalone; main != nil && len(main.Exclude) == 0 {
		for _, r := range main.Require {
			if unresolved[r.Mod.Path] == r.Mod.Version {
				delete(unresolved, r.Mod.Path)
			}
		}
	}
	return len(unresolved) == 0 || confirmModuleVersions(ctx, req, unresolved)
}

// implicitGoVersion is Go's default when a module omits its go directive.
const implicitGoVersion = "1.16"

// languageVersion lets go/types enforce the declaring module's language rules.
// The standard library has no module. A newer module can still use declarations
// that the embedded checker understands.
func (m *goListModule) languageVersion() string {
	if m == nil {
		return ""
	}
	lang := version.Lang("go" + cmp.Or(m.GoVersion, implicitGoVersion))
	if version.Compare(lang, runtime.Version()) > 0 {
		return ""
	}
	return lang
}

// matchesMain accounts for go list reporting the implicit Go version in
// a standalone module and leaving it empty in a workspace.
func (m *goListModule) matchesMain(want *goListModule) bool {
	return m.Main && want != nil && sameDirectory(m.Dir, want.Dir) &&
		cmp.Or(m.GoVersion, implicitGoVersion) == cmp.Or(want.GoVersion, implicitGoVersion)
}

// replacementRequirementsMatch detects a restored go.mod that needs a higher
// version than the listing used. A targeted go list -m can still report the
// root's explicit version even when a package build would require go mod tidy.
func (in *discoveryInputs) replacementRequirementsMatch(m *goListModule, selected map[string]*goListModule) bool {
	if in.standalone == nil || m.Replace == nil || m.Replace.Version != "" || m.GoMod == "" {
		return true
	}
	data, err := os.ReadFile(m.GoMod)
	if err != nil {
		return false
	}
	file, err := modfile.ParseLax(m.GoMod, data, nil)
	return err == nil && file.Module != nil && checkRequirements(in.standalone, file, selected) == nil
}

// replacementMatches checks the version-specific directive before the
// wildcard. Go reports local targets relative to the active workspace.
func (in *discoveryInputs) replacementMatches(m *goListModule) bool {
	want, ok := in.replacements[module.Version{Path: m.Path, Version: m.Version}]
	if !ok {
		want = in.replacements[module.Version{Path: m.Path}]
	}
	if m.Replace == nil {
		return want.Path == ""
	}
	if m.Replace.Version != want.Version {
		return false
	}
	if want.Version == "" {
		return sameDirectory(m.Replace.Dir, want.Path)
	}
	return m.Replace.Path == want.Path
}

// sameDirectory uses the same identity check as os.Getwd when a path
// can have more than one spelling, including on case-insensitive volumes.
func sameDirectory(a, b string) bool {
	if a == b {
		return a != ""
	}
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	return err == nil && os.SameFile(left, right)
}
