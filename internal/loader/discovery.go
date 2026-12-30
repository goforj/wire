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
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// goListFields excludes transitive dependency lists and other data that would
// otherwise be encoded and discarded for every package in the graph.
const goListFields = "ImportPath,Name,Dir,DepOnly,Export,GoFiles,CgoFiles,CompiledGoFiles,Imports,ImportMap,Module,Error"

type goListRequest struct {
	Fresh        bool
	WD           string
	Env          []string
	Tags         string
	Patterns     []string
	SkipCompiled bool
}

// runGoList shares input validation with generation for callers that only need metadata.
func runGoList(ctx context.Context, req goListRequest) (map[string]*packageMeta, error) {
	if req.Fresh {
		return listPackages(ctx, req)
	}
	cache, err := discover[struct{}](ctx, req, "", nil)
	if err != nil {
		return nil, err
	}
	return cache.meta, nil
}

// listPackages reuses Go's existing exports without compiling the application
// just to inspect it. Go still owns file selection and native compilation.
func listPackages(ctx context.Context, req goListRequest) (map[string]*packageMeta, error) {
	if req.SkipCompiled && ModeFromEnv(req.Env) == ModeAuto && nativeDeclarationSizes(req.Env) {
		meta, err := goList(ctx, req, true)
		if err == nil {
			return meta, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		debugf(ctx, "loader.discovery.build=%q", err)
	}
	return goList(ctx, req, false)
}

// goList uses -n to ask which packages already have current exports. A missing
// dependency outside the workspace needs an ordinary listing before type checking.
func goList(ctx context.Context, req goListRequest, plan bool) (map[string]*packageMeta, error) {
	args := []string{"list", "-json=" + goListFields, "-e", "-export", "-deps"}
	var workspace string
	if plan {
		args = append(args, "-n")
		workspace = detectModuleRoot(req.WD)
	} else if !req.SkipCompiled {
		args = append(args, "-compiled")
	}
	if req.Tags != "" {
		args = append(args, "-tags=wireinject "+req.Tags)
	} else {
		args = append(args, "-tags=wireinject")
	}
	args = append(args, "--")
	args = append(args, req.Patterns...)

	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = req.WD
	if len(req.Env) > 0 {
		cmd.Env = req.Env
	} else {
		cmd.Env = os.Environ()
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	// Dry runs print the entire build script to stderr, even on success.
	if !plan {
		cmd.Stderr = &stderr
	}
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
		meta.Dir = canonicalLoaderPath(meta.Dir)
		if plan && meta.Export == "" && meta.ImportPath != "unsafe" && !canCheckLocalSource(workspace, &meta) {
			logTiming(ctx, "loader.discovery.plan.wall", goListStart)
			return nil, fmt.Errorf("missing compiler export for %s", meta.ImportPath)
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
