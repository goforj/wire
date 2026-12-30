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
	"go/ast"
	"go/token"
	"sync/atomic"

	"golang.org/x/tools/go/packages"
)

// Mode selects how Wire loads packages for analysis.
type Mode string

const (
	// ModeAuto lets Wire choose a loader for the requested packages.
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
	meta       map[string]*packageMeta
	sources    map[string]checkedSource
	localTypes declarationBundle
	cacheTypes bool
	sourceOnly bool
	stale      atomic.Bool
}

// PackageLoadRequest describes one set of targets and their build environment.
type PackageLoadRequest struct {
	// FreshDiscovery keeps explicit cache opt-outs independent of saved package selections.
	FreshDiscovery bool
	// SourcePackages identifies declarations that need exact source positions or private names.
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

// PackageLoadResult retains the declaration snapshot for diagnostic fallback.
type PackageLoadResult struct {
	// SourceInjector identifies a single injector checked with its local
	// function bodies and all its required imports.
	SourceInjector bool
	Discovery      *DiscoverySnapshot
	Packages       []*packages.Package
	Backend        Mode
	FallbackReason FallbackReason
	FallbackDetail string
}

// ParseFileFunc lets callers record parse timings without changing file selection.
type ParseFileFunc func(*token.FileSet, string, []byte) (*ast.File, error)
