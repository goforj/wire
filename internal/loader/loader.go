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
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"strings"
	"sync/atomic"

	"golang.org/x/tools/go/packages"
)

// Mode selects how Wire loads packages for analysis.
type Mode string

const (
	// ModeAuto checks source declarations without requesting compiler exports.
	ModeAuto Mode = "auto"
	// ModeCustom requests the source loader with native fallback.
	ModeCustom Mode = "custom"
	// ModeFallback requests the Go package driver directly.
	ModeFallback Mode = "fallback"
)

// FallbackReason distinguishes an explicit mode from an unsupported package graph.
type FallbackReason string

const (
	// FallbackReasonNone indicates that the selected backend handled the request.
	FallbackReasonNone FallbackReason = ""
	// FallbackReasonForcedFallback identifies an explicit fallback request.
	FallbackReasonForcedFallback FallbackReason = "forced_fallback"
	// FallbackReasonCustomUnsupported identifies a graph that requires the Go package driver.
	FallbackReasonCustomUnsupported FallbackReason = "custom_unsupported"
)

// DiscoverySnapshot keeps Go's package selection consistent across loading paths.
type DiscoverySnapshot struct {
	meta          map[string]*packageMeta
	goarch        string
	sameGoVersion bool
	sources       map[string]checkedSource
	localTypes    declarationBundle
	typesUpdated  bool
	cacheTypes    bool
	sourceOnly    bool
	stale         atomic.Bool
	incomplete    atomic.Bool
	// withBindings replaces the selection only when a declaration actually needs C.
	withBindings func(context.Context) (*DiscoverySnapshot, error)
}

// PackageLoadRequest describes one set of targets and their build environment.
type PackageLoadRequest struct {
	// FreshDiscovery keeps explicit cache opt-outs independent of saved package selections.
	FreshDiscovery bool
	// SourcePackages identifies imports needing initializers, exact columns or private names.
	SourcePackages map[string]bool
	WD             string
	Env            []string
	Tags           string
	Patterns       []string
	Mode           packages.LoadMode
	LoaderMode     Mode
	Fset           *token.FileSet
	ParseFile      ParseFileFunc
	Discovery      *DiscoverySnapshot
}

// PackageLoadResult shares the same package selection across diagnostic retries.
type PackageLoadResult struct {
	Discovery      *DiscoverySnapshot
	Packages       []*packages.Package
	Backend        Mode
	FallbackReason FallbackReason
	FallbackDetail string
}

// Errors reports problems in the requested packages first. If those are clean,
// incomplete imports can still make two distinct provider types compare equal.
func (r *PackageLoadResult) Errors(ctx context.Context, req PackageLoadRequest) []error {
	var errs []error
	var broken []*packages.Package
	for _, root := range r.Packages {
		for _, issue := range root.Errors {
			// A direct import can surface as a type error before the loader
			// reaches the missing package's own diagnostic.
			if name, ok := strings.CutPrefix(issue.Msg, "could not import "); ok {
				path, _, _ := strings.Cut(name, " ")
				if hint := missingImportHint(root.Imports[path], r.Packages); hint != "" {
					issue.Msg = hint
				}
			}
			errs = append(errs, issue)
		}
		if root.IllTyped {
			broken = append(broken, root)
		}
	}
	if len(errs) != 0 || len(broken) == 0 {
		return errs
	}
	err := dependencyError(broken)
	if err == nil {
		return nil
	}
	// Rebuilding Wire cannot fix a package selection error reported by Go.
	if issue, ok := err.(packages.Error); ok && issue.Kind == packages.ListError {
		return []error{err}
	}
	if hint := rebuildHint(r.Discovery, projectToolchain(ctx, req)); hint != "" {
		err = fmt.Errorf("%w\n%s", err, hint)
	}
	return []error{err}
}

// missingImportHint replaces Go's download advice only for missing packages
// inside a selected main module. A nested module may need its own dependency.
func missingImportHint(dep *packages.Package, roots []*packages.Package) string {
	if dep == nil || dep.Name != "" || len(dep.Errors) == 0 {
		return ""
	}
	issue := dep.Errors[0]
	if issue.Kind != packages.ListError || !(strings.HasPrefix(issue.Msg, "no required module provides package ") ||
		strings.HasPrefix(issue.Msg, "cannot find module providing package ")) {
		return ""
	}
	for _, root := range roots {
		m := root.Module
		if m == nil || !m.Main || m.Dir == "" || !hasModulePrefix(dep.PkgPath, m.Path) {
			continue
		}
		dir := filepath.Join(m.Dir, filepath.FromSlash(strings.TrimPrefix(dep.PkgPath, m.Path)))
		if detectModuleRoot(dir) == canonicalLoaderPath(m.Dir) {
			return fmt.Sprintf("package %s is missing. Check the import path. If the package is generated, run its generator before Wire.", dep.PkgPath)
		}
	}
	return ""
}

// dependencyError finds the original invalid declaration before a dependent
// package can obscure its source location with a secondary type error.
func dependencyError(roots []*packages.Package) error {
	for pkg := range packages.Postorder(roots) {
		for _, issue := range pkg.Errors {
			// Only type errors have positions we can check against function bodies.
			if issue.Kind != packages.TypeError {
				if hint := missingImportHint(pkg, roots); hint != "" {
					issue.Msg = hint
				}
				return issue
			}
		}
		for _, issue := range pkg.TypeErrors {
			if !inFunctionBody(pkg.Syntax, issue.Pos) {
				return issue
			}
		}
	}
	return nil
}

// inFunctionBody preserves targeted generation when an imported function's
// implementation is unfinished but its declaration is usable.
func inFunctionBody(files []*ast.File, pos token.Pos) bool {
	for _, file := range files {
		if pos < file.FileStart || pos >= file.FileEnd {
			continue
		}
		// Every block in a Go file is inside a function or function literal.
		for node := range ast.Preorder(file) {
			if block, ok := node.(*ast.BlockStmt); ok && block.Pos() <= pos && pos < block.End() {
				return true
			}
		}
	}
	return false
}

// ParseFileFunc lets callers record parse timings without changing file selection.
type ParseFileFunc func(*token.FileSet, string, []byte) (*ast.File, error)
