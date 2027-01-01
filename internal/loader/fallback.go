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
	"errors"
	"go/token"
	"strings"

	"golang.org/x/tools/go/packages"
)

func fallbackReasonDetail(mode Mode, detail string) (FallbackReason, string) {
	switch mode {
	case ModeFallback:
		return FallbackReasonForcedFallback, ""
	default:
		return FallbackReasonCustomUnsupported, detail
	}
}

// LoadPackages keeps the package driver and the older custom loader available
// only to callers who explicitly request them.
func LoadPackages(ctx context.Context, req PackageLoadRequest) (*PackageLoadResult, error) {
	if req.LoaderMode != ModeCustom && req.LoaderMode != ModeFallback {
		return loadInjectorDeclarations(ctx, req)
	}
	var unsupported unsupportedError
	if req.LoaderMode != ModeFallback {
		result, err := loadPackagesCustom(ctx, req, false)
		if err == nil {
			return result, nil
		}
		if !errors.As(err, &unsupported) {
			return nil, err
		}
	}
	// The package driver selects and reads its own files. Its results cannot
	// be published under the earlier discovery snapshot's fingerprints.
	if req.Discovery != nil {
		req.Discovery.stale.Store(true)
	}
	if err := checkOverlay(ctx, goListRequest{WD: req.WD, Env: req.Env}); err != nil {
		return nil, err
	}
	result := &PackageLoadResult{
		Backend: ModeFallback,
	}
	result.FallbackReason, result.FallbackDetail = fallbackReasonDetail(req.LoaderMode, unsupported.reason)
	cfg := &packages.Config{
		Context:    ctx,
		Mode:       req.Mode,
		Dir:        req.WD,
		Env:        packageSelectionEnv(req.Env),
		BuildFlags: []string{"-tags=" + strings.Join(wireBuildTags(req.Tags), ",")},
		Fset:       req.Fset,
	}
	if cfg.Fset == nil {
		cfg.Fset = token.NewFileSet()
	}
	if req.ParseFile != nil {
		cfg.ParseFile = req.ParseFile
	}
	escaped := make([]string, len(req.Patterns))
	for i := range req.Patterns {
		escaped[i] = "pattern=" + req.Patterns[i]
	}
	pkgs, err := packages.Load(cfg, escaped...)
	if err != nil {
		return nil, err
	}
	result.Packages = pkgs
	return result, nil
}
