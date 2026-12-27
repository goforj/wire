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
	importerpkg "go/importer"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"
)

type unsupportedError struct {
	reason string
}

func (e unsupportedError) Error() string { return e.reason }

// packageMeta preserves Go's file classification so native sources cannot disappear during cached discovery.
type packageMeta struct {
	ImportPath      string
	Name            string
	Dir             string
	DepOnly         bool
	Export          string
	GoFiles         []string
	CgoFiles        []string
	CompiledGoFiles []string
	Imports         []string
	ImportMap       map[string]string
	Module          *goListModule
	Error           *goListError
}

type goListModule struct {
	Path    string
	Version string
	Main    bool
	Dir     string
	GoMod   string
	// GoVersion is the effective language version of the module (for
	// example, "1.25.0"), used when type-checking source.
	GoVersion string
	Replace   *goListModule
}

type goListError struct {
	Err string
}

type customValidator struct {
	fset     *token.FileSet
	env      []string
	meta     map[string]*packageMeta
	touched  map[string]struct{}
	packages map[string]*types.Package
	importer types.Importer
	loading  map[string]bool
}

type customTypedGraphLoader struct {
	workspace        string
	ctx              context.Context
	env              []string
	fset             *token.FileSet
	meta             map[string]*packageMeta
	targets          map[string]struct{}
	parseFile        ParseFileFunc
	packages         map[string]*packages.Package
	typesPkgs        map[string]*types.Package
	importer         types.Importer
	loading          map[string]bool
	isLocalCache     map[string]bool
	artifactPrefetch map[string]artifactPrefetchEntry
	stats            typedLoadStats
}

type artifactPrefetchEntry struct {
	path string
	data []byte
	err  error
	ok   bool
}

type typedLoadStats struct {
	read               time.Duration
	parse              time.Duration
	typecheck          time.Duration
	localRead          time.Duration
	externalRead       time.Duration
	localParse         time.Duration
	externalParse      time.Duration
	localTypecheck     time.Duration
	externalTypecheck  time.Duration
	filesRead          int
	packages           int
	localPackages      int
	externalPackages   int
	localFilesRead     int
	externalFilesRead  int
	artifactRead       time.Duration
	artifactPath       time.Duration
	artifactDecode     time.Duration
	artifactImportLink time.Duration
	artifactWrite      time.Duration
	artifactPrefetch   time.Duration
	rootLoad           time.Duration
	discovery          time.Duration
	artifactHits       int
	artifactMisses     int
	artifactWrites     int
}

type artifactPolicy struct {
	read  bool
	write bool
}

func validateTouchedPackagesCustom(ctx context.Context, req TouchedValidationRequest) (*TouchedValidationResult, error) {
	if len(req.Touched) == 0 {
		return &TouchedValidationResult{Backend: ModeCustom}, nil
	}
	meta, err := discoverTouchedMetadata(ctx, req)
	if err != nil {
		return nil, err
	}
	validator := &customValidator{
		fset:     token.NewFileSet(),
		env:      req.Env,
		meta:     meta,
		touched:  make(map[string]struct{}, len(req.Touched)),
		packages: make(map[string]*types.Package, len(meta)),
		importer: importerpkg.ForCompiler(token.NewFileSet(), "gc", nil),
		loading:  make(map[string]bool, len(meta)),
	}
	for _, path := range req.Touched {
		if !metadataMatchesFingerprint(path, meta, req.Local) {
			return nil, unsupportedError{reason: "metadata fingerprint mismatch"}
		}
		validator.touched[path] = struct{}{}
	}
	out := make([]*packages.Package, 0, len(req.Touched))
	for _, path := range req.Touched {
		pkg, err := validator.validatePackage(path)
		if err != nil {
			return nil, err
		}
		out = append(out, pkg)
	}
	return &TouchedValidationResult{
		Packages: out,
		Backend:  ModeCustom,
	}, nil
}

func loadRootGraphCustom(ctx context.Context, req RootLoadRequest) (*RootLoadResult, error) {
	meta, discoveryDuration, err := loadCustomMeta(ctx, goListRequest{
		WD:           req.WD,
		Env:          req.Env,
		Tags:         req.Tags,
		Patterns:     req.Patterns,
		NeedDeps:     req.NeedDeps,
		SkipCompiled: true,
	})
	if err != nil {
		return nil, err
	}
	logDuration(ctx, "loader.custom.root.discovery", discoveryDuration)
	pkgs := packageStubGraphFromMeta(nil, meta)
	rootPaths := nonDepRootImportPaths(meta)
	roots := make([]*packages.Package, 0, len(rootPaths))
	for _, path := range rootPaths {
		if pkg := pkgs[path]; pkg != nil {
			roots = append(roots, pkg)
		}
	}
	if len(roots) == 0 {
		return nil, unsupportedError{reason: "no root packages from metadata"}
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].PkgPath < roots[j].PkgPath })
	return &RootLoadResult{
		Packages:  roots,
		Backend:   ModeCustom,
		Discovery: discoverySnapshotForMeta(meta, req.NeedDeps),
	}, nil
}

func loadTypedPackageGraphCustom(ctx context.Context, req LazyLoadRequest) (*LazyLoadResult, error) {
	stopProfile, profileErr := startLoaderCPUProfile(req.Env)
	if profileErr != nil {
		return nil, profileErr
	}
	if stopProfile != nil {
		defer stopProfile()
	}
	var (
		meta map[string]*packageMeta
		err  error
	)
	meta, discoveryDuration, err := loadCustomLazyMeta(ctx, req)
	if err != nil {
		return nil, err
	}
	roots, err := loadCustomPackagesFromMeta(ctx, req.WD, req.Env, req.Fset, meta, map[string]struct{}{req.Package: {}}, []string{req.Package}, req.ParseFile, discoveryDuration, "lazy")
	if err != nil {
		return nil, err
	}
	return &LazyLoadResult{
		Packages: roots,
		Backend:  ModeCustom,
	}, nil
}

func loadPackagesCustom(ctx context.Context, req PackageLoadRequest) (*PackageLoadResult, error) {
	var (
		meta              map[string]*packageMeta
		discoveryDuration time.Duration
		err               error
	)
	if req.Discovery != nil && len(req.Discovery.meta) > 0 {
		meta = req.Discovery.meta
	} else {
		meta, discoveryDuration, err = loadCustomMeta(ctx, goListRequest{
			WD:       req.WD,
			Env:      req.Env,
			Tags:     req.Tags,
			Patterns: req.Patterns,
			NeedDeps: true,
		})
	}
	if err != nil {
		return nil, err
	}
	rootPaths := nonDepRootImportPaths(meta)
	targets := make(map[string]struct{}, len(rootPaths))
	for _, path := range rootPaths {
		targets[path] = struct{}{}
	}
	roots, err := loadCustomPackagesFromMeta(ctx, req.WD, req.Env, req.Fset, meta, targets, rootPaths, req.ParseFile, discoveryDuration, "typed")
	if err != nil {
		return nil, err
	}
	return &PackageLoadResult{
		Packages: roots,
		Backend:  ModeCustom,
	}, nil
}

// loadCustomPackagesFromMeta rejects native source before import errors can hide the fallback signal.
func loadCustomPackagesFromMeta(ctx context.Context, wd string, env []string, fset *token.FileSet, meta map[string]*packageMeta, targets map[string]struct{}, rootPaths []string, parseFile ParseFileFunc, discoveryDuration time.Duration, mode string) ([]*packages.Package, error) {
	if len(meta) == 0 {
		return nil, unsupportedError{reason: "empty go list result"}
	}
	if len(rootPaths) == 0 {
		return nil, unsupportedError{reason: "no root packages from metadata"}
	}
	workspace := detectModuleRoot(wd)
	for _, pkg := range meta {
		if pkg != nil && len(pkg.CgoFiles) != 0 && isLocalSourcePackage(workspace, pkg) {
			return nil, unsupportedError{reason: "local cgo source requires the native Go package loader"}
		}
	}
	if fset == nil {
		fset = token.NewFileSet()
	}
	l := newCustomTypedGraphLoader(ctx, wd, env, fset, meta, targets, parseFile, discoveryDuration)
	roots, err := loadCustomRootPackages(l, rootPaths)
	if err != nil {
		return nil, err
	}
	logTypedLoadStats(ctx, mode, l.stats)
	return roots, nil
}

func loadCustomMeta(ctx context.Context, req goListRequest) (map[string]*packageMeta, time.Duration, error) {
	start := time.Now()
	meta, err := runGoList(ctx, req)
	duration := time.Since(start)
	if err != nil {
		return nil, duration, err
	}
	if len(meta) == 0 {
		return nil, duration, unsupportedError{reason: "empty go list result"}
	}
	return meta, duration, nil
}

func loadCustomLazyMeta(ctx context.Context, req LazyLoadRequest) (map[string]*packageMeta, time.Duration, error) {
	if req.Discovery != nil && len(req.Discovery.meta) > 0 {
		return req.Discovery.meta, 0, nil
	}
	return loadCustomMeta(ctx, goListRequest{
		WD:       req.WD,
		Env:      req.Env,
		Tags:     req.Tags,
		Patterns: []string{req.Package},
		NeedDeps: true,
	})
}

func loadCustomRootPackages(l *customTypedGraphLoader, paths []string) ([]*packages.Package, error) {
	prefetchStart := time.Now()
	l.prefetchArtifacts()
	l.stats.artifactPrefetch = time.Since(prefetchStart)

	rootLoadStart := time.Now()
	roots := make([]*packages.Package, 0, len(paths))
	for _, path := range paths {
		root, err := l.loadPackage(path)
		if err != nil {
			return nil, err
		}
		roots = append(roots, root)
	}
	l.stats.rootLoad = time.Since(rootLoadStart)
	sort.Slice(roots, func(i, j int) bool { return roots[i].PkgPath < roots[j].PkgPath })
	return roots, nil
}

func (v *customValidator) validatePackage(path string) (*packages.Package, error) {
	meta := v.meta[path]
	if meta == nil {
		return nil, unsupportedError{reason: "missing metadata for touched package"}
	}
	if v.loading[path] {
		return nil, unsupportedError{reason: "touched package cycle"}
	}
	v.loading[path] = true
	defer delete(v.loading, path)
	pkg := packageStub(v.fset, meta)
	if appendPackageMetaError(pkg, meta) {
		return pkg, nil
	}
	files, errs := v.parseFiles(metaFiles(meta))
	pkg.Errors = append(pkg.Errors, errs...)
	if len(files) == 0 {
		return pkg, nil
	}

	tpkg := types.NewPackage(meta.ImportPath, meta.Name)
	v.packages[meta.ImportPath] = tpkg
	info := newTypesInfo()
	importer := importerFunc(func(importPath string) (*types.Package, error) {
		if importPath == "unsafe" {
			return types.Unsafe, nil
		}
		target := resolvedImportTarget(meta, importPath)
		if _, ok := v.touched[target]; ok {
			if typed := v.packages[target]; typed != nil && typed.Complete() {
				if depMeta := v.meta[target]; depMeta != nil {
					pkg.Imports[importPath] = touchedPackageStub(v.fset, depMeta)
				}
				return typed, nil
			}
			checked, err := v.validatePackage(target)
			if err != nil {
				return nil, err
			}
			pkg.Imports[importPath] = checked
			if len(checked.Errors) > 0 {
				return nil, fmt.Errorf("touched dependency %s has errors", target)
			}
			if typed := v.packages[target]; typed != nil {
				return typed, nil
			}
			return nil, unsupportedError{reason: "missing typed touched dependency"}
		}
		dep, err := v.importFromExport(target)
		if err == nil {
			if depMeta := v.meta[target]; depMeta != nil {
				pkg.Imports[importPath] = touchedPackageStub(v.fset, depMeta)
			} else {
				pkg.Imports[importPath] = &packages.Package{PkgPath: target, Name: dep.Name()}
			}
		}
		return dep, err
	})
	var typeErrors []packages.Error
	cfg := &types.Config{
		Importer:  importer,
		Sizes:     typeSizesForEnv(v.env),
		GoVersion: typeGoVersionForMeta(meta),
		Error: func(err error) {
			typeErrors = append(typeErrors, toPackagesError(v.fset, err))
		},
	}
	checker := types.NewChecker(cfg, v.fset, tpkg, info)
	if err := checker.Files(files); err != nil && len(typeErrors) == 0 {
		typeErrors = append(typeErrors, toPackagesError(v.fset, err))
	}
	pkg.Syntax = files
	pkg.Types = tpkg
	pkg.TypesInfo = info
	typeErrors = append(typeErrors, v.validateDeclaredImports(meta, files)...)
	pkg.Errors = append(pkg.Errors, typeErrors...)
	return pkg, nil
}

func (l *customTypedGraphLoader) loadPackage(path string) (*packages.Package, error) {
	if path == "C" {
		if pkg := l.packages[path]; pkg != nil {
			return pkg, nil
		}
		tpkg := l.typesPkgs[path]
		if tpkg == nil {
			tpkg = types.NewPackage("C", "C")
			l.typesPkgs[path] = tpkg
		}
		pkg := &packages.Package{
			ID:      "C",
			Name:    "C",
			PkgPath: "C",
			Fset:    l.fset,
			Imports: make(map[string]*packages.Package),
			Types:   tpkg,
		}
		l.packages[path] = pkg
		return pkg, nil
	}
	meta := l.meta[path]
	if meta == nil {
		return nil, unsupportedError{reason: "missing lazy-load metadata for " + path}
	}
	pkg := l.packages[path]
	if l.loading[path] {
		if pkg != nil {
			return pkg, nil
		}
		return nil, unsupportedError{reason: "lazy-load cycle"}
	}
	if pkg != nil && (pkg.Types != nil || len(pkg.Errors) > 0) {
		return pkg, nil
	}
	l.loading[path] = true
	defer delete(l.loading, path)
	l.stats.packages++
	_, isTarget := l.targets[path]
	isLocal := l.isLocalPackage(path, meta)
	if isLocal {
		l.stats.localPackages++
	} else {
		l.stats.externalPackages++
	}

	if pkg == nil {
		pkg = packageStub(l.fset, meta)
		l.packages[path] = pkg
	}
	needFullState := isTarget || isLocal || packageImportsWire(meta)
	artifact := l.artifactPolicy(meta, isTarget, isLocal)
	if artifact.read {
		if typed, ok := l.readArtifact(path, meta, isLocal); ok {
			if !packageHasProviderSetVar(typed) {
				linkStart := time.Now()
				if err := l.linkPackageImports(pkg, meta); err != nil {
					return nil, err
				}
				l.stats.artifactImportLink += time.Since(linkStart)
				pkg.Types = typed
				pkg.TypesInfo = nil
				pkg.Syntax = nil
				return pkg, nil
			}
			// Provider sets need their source AST and type information, so
			// fall through to the source-loading path instead of reusing the
			// artifact.
			needFullState = true
		}
	}
	files, parseErrs := l.parseFiles(metaFiles(meta), isLocal)
	pkg.Errors = append(pkg.Errors, parseErrs...)
	if len(files) == 0 {
		appendPackageMetaError(pkg, meta)
		return pkg, nil
	}

	tpkg := l.typesPkgs[path]
	if tpkg == nil || tpkg.Complete() || (tpkg.Scope() != nil && len(tpkg.Scope().Names()) > 0) {
		tpkg = types.NewPackage(meta.ImportPath, meta.Name)
		l.typesPkgs[path] = tpkg
	}
	var info *types.Info
	if needFullState {
		info = newTypesInfo()
	}
	typecheck := func(target *types.Package, info *types.Info) ([]packages.Error, time.Duration) {
		var typeErrors []packages.Error
		cfg := &types.Config{
			Sizes:            typeSizesForEnv(l.env),
			GoVersion:        typeGoVersionForMeta(meta),
			IgnoreFuncBodies: !isLocal,
			Importer: importerFunc(func(importPath string) (*types.Package, error) {
				if importPath == "unsafe" {
					return types.Unsafe, nil
				}
				target := resolvedImportTarget(meta, importPath)
				dep, err := l.loadPackage(target)
				if err != nil {
					return nil, err
				}
				pkg.Imports[importPath] = dep
				if dep.Types != nil {
					return dep.Types, nil
				}
				if typed := l.typesPkgs[target]; typed != nil {
					return typed, nil
				}
				if len(dep.Errors) > 0 {
					return nil, dependencyImportError(dep)
				}
				return nil, unsupportedError{reason: "missing typed lazy-load dependency"}
			}),
			Error: func(err error) {
				typeErrors = append(typeErrors, toPackagesError(l.fset, err))
			},
		}
		checker := types.NewChecker(cfg, l.fset, target, info)
		typecheckStart := time.Now()
		if err := l.checkFiles(path, checker, files); err != nil && len(typeErrors) == 0 {
			typeErrors = append(typeErrors, toPackagesError(l.fset, err))
		}
		return typeErrors, time.Since(typecheckStart)
	}
	typeErrors, typecheckDuration := typecheck(tpkg, info)
	if !needFullState && packageHasProviderSetVar(tpkg) {
		// A package can re-export a ProviderSet without importing Wire
		// directly. Re-typecheck it with full state so the source AST and
		// type information are available to Wire.
		needFullState = true
		tpkg = types.NewPackage(meta.ImportPath, meta.Name)
		l.typesPkgs[path] = tpkg
		info = newTypesInfo()
		var secondDuration time.Duration
		typeErrors, secondDuration = typecheck(tpkg, info)
		typecheckDuration += secondDuration
	}
	l.stats.typecheck += typecheckDuration
	if isLocal {
		l.stats.localTypecheck += typecheckDuration
	} else {
		l.stats.externalTypecheck += typecheckDuration
	}
	if needFullState {
		pkg.Syntax = files
	} else {
		pkg.Syntax = nil
	}
	pkg.Types = tpkg
	pkg.TypesInfo = info
	pkg.Errors = append(pkg.Errors, typeErrors...)
	if needFullState && !isLocal {
		artifact = artifactPolicy{}
	}
	if artifact.write && len(pkg.Errors) == 0 {
		_ = l.writeArtifact(meta, tpkg, isLocal)
	}
	return pkg, nil
}

func (l *customTypedGraphLoader) artifactPolicy(meta *packageMeta, isTarget, isLocal bool) artifactPolicy {
	if !loaderArtifactEnabled(l.env) || isTarget {
		return artifactPolicy{}
	}
	if !isLocal && packageImportsWire(meta) {
		return artifactPolicy{}
	}
	policy := artifactPolicy{write: true}
	if !isLocal {
		policy.read = true
	}
	return policy
}

func (l *customTypedGraphLoader) linkPackageImports(pkg *packages.Package, meta *packageMeta) error {
	for _, imp := range meta.Imports {
		dep, err := l.loadPackage(resolvedImportTarget(meta, imp))
		if err != nil {
			return err
		}
		pkg.Imports[imp] = dep
	}
	return nil
}

func (l *customTypedGraphLoader) checkFiles(path string, checker *types.Checker, files []*ast.File) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = unsupportedError{reason: fmt.Sprintf("typecheck panic in %s: %v", path, r)}
		}
	}()
	return checker.Files(files)
}

func (l *customTypedGraphLoader) readArtifact(path string, meta *packageMeta, isLocal bool) (*types.Package, bool) {
	start := time.Now()
	entry, prefetched := l.artifactPrefetch[path]
	var data []byte
	if prefetched {
		if entry.err != nil {
			debugf(l.ctx, "loader.artifact.read_miss pkg=%s local=%t reason=prefetch_error err=%v", path, isLocal, entry.err)
			l.stats.artifactMisses++
			return nil, false
		}
		data = entry.data
	} else {
		pathStart := time.Now()
		artifactPath, err := loaderArtifactPath(l.env, meta, isLocal)
		l.stats.artifactPath += time.Since(pathStart)
		if err != nil {
			debugf(l.ctx, "loader.artifact.read_miss pkg=%s local=%t reason=path_error err=%v", path, isLocal, err)
			l.stats.artifactRead += time.Since(start)
			l.stats.artifactMisses++
			return nil, false
		}
		readStart := time.Now()
		data, err = os.ReadFile(artifactPath)
		l.stats.artifactRead += time.Since(readStart)
		if err != nil {
			debugf(l.ctx, "loader.artifact.read_miss pkg=%s local=%t reason=read_error err=%v", path, isLocal, err)
			l.stats.artifactMisses++
			return nil, false
		}
	}
	// Load every dependency before decoding the export data so the decoder
	// binds references to the same *types.Package objects that the rest of
	// the graph will use. Decoding first would create incomplete placeholders
	// that are later replaced during source loading, splitting type identity.
	preloadStart := time.Now()
	for _, imp := range meta.Imports {
		target := resolvedImportTarget(meta, imp)
		if target == "unsafe" {
			// Keep the global types.Unsafe out of the imports map: export data
			// decoding may call SetImports on packages in the map, and
			// mutating types.Unsafe concurrently across loaders is a data race.
			continue
		}
		dep, err := l.loadPackage(target)
		if err != nil {
			debugf(l.ctx, "loader.artifact.read_miss pkg=%s local=%t reason=preload_dep_error dep=%s err=%v", path, isLocal, target, err)
			l.stats.artifactRead += time.Since(start)
			l.stats.artifactMisses++
			return nil, false
		}
		if dep != nil && dep.Types != nil {
			l.typesPkgs[target] = dep.Types
		}
	}
	l.stats.artifactImportLink += time.Since(preloadStart)
	decodeStart := time.Now()
	tpkg, err := readLoaderArtifactData(data, l.fset, l.typesPkgs, path)
	l.stats.artifactDecode += time.Since(decodeStart)
	if err != nil {
		debugf(l.ctx, "loader.artifact.read_miss pkg=%s local=%t reason=decode_error err=%v", path, isLocal, err)
		l.stats.artifactRead += time.Since(start)
		l.stats.artifactMisses++
		return nil, false
	}
	l.stats.artifactHits++
	l.typesPkgs[path] = tpkg
	return tpkg, true
}

func (l *customTypedGraphLoader) prefetchArtifacts() {
	if !loaderArtifactEnabled(l.env) {
		return
	}
	candidates := make([]string, 0, len(l.meta))
	for path, meta := range l.meta {
		_, isTarget := l.targets[path]
		isLocal := l.isLocalPackage(path, meta)
		if l.artifactPolicy(meta, isTarget, isLocal).read {
			candidates = append(candidates, path)
		}
	}
	sort.Strings(candidates)
	if len(candidates) == 0 {
		return
	}
	type result struct {
		pkg   string
		entry artifactPrefetchEntry
		dur   time.Duration
	}
	jobs := make(chan string, len(candidates))
	results := make(chan result, len(candidates))
	workers := 8
	if len(candidates) < workers {
		workers = len(candidates)
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for path := range jobs {
				start := time.Now()
				meta := l.meta[path]
				isLocal := l.isLocalPackage(path, meta)
				artifactPath, err := loaderArtifactPath(l.env, meta, isLocal)
				entry := artifactPrefetchEntry{path: artifactPath}
				if err == nil {
					data, readErr := os.ReadFile(artifactPath)
					if readErr != nil {
						entry.err = readErr
					} else {
						entry.data = data
						entry.ok = true
					}
				} else {
					entry.err = err
				}
				results <- result{pkg: path, entry: entry, dur: time.Since(start)}
			}
		}()
	}
	for _, path := range candidates {
		jobs <- path
	}
	close(jobs)
	wg.Wait()
	close(results)
	for res := range results {
		l.artifactPrefetch[res.pkg] = res.entry
		l.stats.artifactRead += res.dur
		pathStart := time.Now()
		_ = res.entry.path
		l.stats.artifactPath += time.Since(pathStart)
	}
}

func (l *customTypedGraphLoader) writeArtifact(meta *packageMeta, pkg *types.Package, isLocal bool) error {
	start := time.Now()
	artifactPath, err := loaderArtifactPath(l.env, meta, isLocal)
	if err != nil {
		debugf(l.ctx, "loader.artifact.write_skip pkg=%s local=%t reason=path_error err=%v", meta.ImportPath, isLocal, err)
		l.stats.artifactWrite += time.Since(start)
		return err
	}
	if artifactUpToDate(l.env, artifactPath, meta, isLocal) {
		debugf(l.ctx, "loader.artifact.write_skip pkg=%s local=%t reason=up_to_date", meta.ImportPath, isLocal)
		l.stats.artifactWrite += time.Since(start)
		return nil
	}
	writeErr := writeLoaderArtifact(artifactPath, l.fset, pkg)
	l.stats.artifactWrite += time.Since(start)
	if writeErr == nil {
		l.stats.artifactWrites++
		debugf(l.ctx, "loader.artifact.write_ok pkg=%s local=%t path=%s", meta.ImportPath, isLocal, artifactPath)
	} else {
		debugf(l.ctx, "loader.artifact.write_fail pkg=%s local=%t err=%v", meta.ImportPath, isLocal, writeErr)
	}
	if writeErr != nil {
		return writeErr
	}
	return nil
}

func (l *customTypedGraphLoader) isLocalPackage(importPath string, meta *packageMeta) bool {
	if local, ok := l.isLocalCache[importPath]; ok {
		return local
	}
	local := isLocalSourcePackage(l.workspace, meta)
	l.isLocalCache[importPath] = local
	return local
}

func (v *customValidator) importFromExport(path string) (*types.Package, error) {
	if typed := v.packages[path]; typed != nil && typed.Complete() {
		return typed, nil
	}
	if v.importer != nil {
		if imported, err := v.importer.Import(path); err == nil {
			v.packages[path] = imported
			return imported, nil
		}
	}
	meta := v.meta[path]
	if meta == nil {
		return nil, unsupportedError{reason: "missing dependency metadata"}
	}
	if meta.Export == "" {
		return v.loadDependencyFromSource(path)
	}
	exportPath := meta.Export
	if !filepath.IsAbs(exportPath) {
		exportPath = filepath.Join(meta.Dir, exportPath)
	}
	f, err := os.Open(exportPath)
	if err != nil {
		return nil, unsupportedError{reason: "open export data"}
	}
	defer f.Close()
	r, err := gcexportdata.NewReader(f)
	if err != nil {
		return nil, unsupportedError{reason: "read export data"}
	}
	view := make(map[string]*types.Package, len(v.packages))
	for pkgPath, pkg := range v.packages {
		view[pkgPath] = pkg
	}
	tpkg, err := gcexportdata.Read(r, v.fset, view, path)
	if err != nil {
		return v.loadDependencyFromSource(path)
	}
	v.packages[path] = tpkg
	return tpkg, nil
}

func (v *customValidator) loadDependencyFromSource(path string) (*types.Package, error) {
	if typed := v.packages[path]; typed != nil && typed.Complete() {
		return typed, nil
	}
	meta := v.meta[path]
	if meta == nil {
		return nil, unsupportedError{reason: "missing source dependency metadata"}
	}
	if v.loading[path] {
		if typed := v.packages[path]; typed != nil {
			return typed, nil
		}
		return nil, unsupportedError{reason: "dependency cycle"}
	}
	v.loading[path] = true
	defer delete(v.loading, path)

	tpkg := v.packages[path]
	if tpkg == nil {
		tpkg = types.NewPackage(meta.ImportPath, meta.Name)
		v.packages[path] = tpkg
	}
	files, errs := v.parseFiles(metaFiles(meta))
	if len(errs) > 0 {
		return nil, unsupportedError{reason: "dependency parse error"}
	}
	info := newTypesInfo()
	cfg := &types.Config{
		Importer: importerFunc(func(importPath string) (*types.Package, error) {
			if importPath == "unsafe" {
				return types.Unsafe, nil
			}
			target := resolvedImportTarget(meta, importPath)
			if _, ok := v.touched[target]; ok {
				checked, err := v.validatePackage(target)
				if err != nil {
					return nil, err
				}
				if len(checked.Errors) > 0 {
					return nil, unsupportedError{reason: "touched dependency has validation errors"}
				}
				return v.packages[target], nil
			}
			return v.importFromExport(target)
		}),
		Sizes:            typeSizesForEnv(v.env),
		GoVersion:        typeGoVersionForMeta(meta),
		IgnoreFuncBodies: true,
	}
	if err := types.NewChecker(cfg, v.fset, tpkg, info).Files(files); err != nil {
		return nil, unsupportedError{reason: "dependency typecheck error"}
	}
	return tpkg, nil
}

func (v *customValidator) parseFiles(names []string) ([]*ast.File, []packages.Error) {
	files := make([]*ast.File, 0, len(names))
	var errs []packages.Error
	for _, name := range names {
		src, err := os.ReadFile(name)
		if err != nil {
			errs = append(errs, packages.Error{Pos: name + ":1", Msg: err.Error(), Kind: packages.ParseError})
			continue
		}
		f, err := parseGoSourceFile(v.fset, nil, name, src)
		if err != nil {
			errs = appendParseErrors(errs, name, err)
		}
		if f != nil {
			files = append(files, f)
		}
	}
	return files, errs
}

func (l *customTypedGraphLoader) parseFiles(names []string, isLocal bool) ([]*ast.File, []packages.Error) {
	files := make([]*ast.File, 0, len(names))
	var errs []packages.Error
	for _, name := range names {
		readStart := time.Now()
		src, err := os.ReadFile(name)
		readDuration := time.Since(readStart)
		l.stats.read += readDuration
		l.stats.filesRead++
		if isLocal {
			l.stats.localRead += readDuration
			l.stats.localFilesRead++
		} else {
			l.stats.externalRead += readDuration
			l.stats.externalFilesRead++
		}
		if err != nil {
			errs = append(errs, packages.Error{Pos: name + ":1", Msg: err.Error(), Kind: packages.ParseError})
			continue
		}
		var f *ast.File
		parseStart := time.Now()
		f, err = parseGoSourceFile(l.fset, l.parseFile, name, src)
		parseDuration := time.Since(parseStart)
		l.stats.parse += parseDuration
		if isLocal {
			l.stats.localParse += parseDuration
		} else {
			l.stats.externalParse += parseDuration
		}
		if err != nil {
			errs = appendParseErrors(errs, name, err)
		}
		if f != nil {
			files = append(files, f)
		}
	}
	return files, errs
}

func toPackagesError(fset *token.FileSet, err error) packages.Error {
	switch typed := err.(type) {
	case packages.Error:
		return typed
	case types.Error:
		return packages.Error{
			Pos:  typed.Fset.Position(typed.Pos).String(),
			Msg:  typed.Msg,
			Kind: packages.TypeError,
		}
	default:
		pos := "-"
		if fset != nil {
			if te, ok := err.(interface{ Pos() token.Pos }); ok {
				pos = fset.Position(te.Pos()).String()
			}
		}
		return packages.Error{Pos: pos, Msg: err.Error(), Kind: packages.UnknownError}
	}
}

func dependencyImportError(pkg *packages.Package) error {
	if pkg == nil {
		return unsupportedError{reason: "lazy-load dependency has errors"}
	}
	if pkg.Name == "" {
		return fmt.Errorf("invalid package name: %q", pkg.Name)
	}
	for _, err := range pkg.Errors {
		if strings.TrimSpace(err.Msg) == "" {
			continue
		}
		return fmt.Errorf("%s", err.Msg)
	}
	return unsupportedError{reason: "lazy-load dependency has errors"}
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

func (v *customValidator) validateDeclaredImports(meta *packageMeta, files []*ast.File) []packages.Error {
	var errs []packages.Error
	for _, file := range files {
		used := usedImportsInFile(file)
		for _, spec := range file.Imports {
			if spec == nil || spec.Path == nil {
				continue
			}
			path := strings.Trim(spec.Path.Value, "\"")
			if path == "" {
				continue
			}
			target := resolvedImportTarget(meta, path)
			name := importName(spec)
			if name != "_" && name != "." {
				if _, ok := used[name]; !ok {
					errs = append(errs, packages.Error{
						Pos:  v.fset.Position(spec.Pos()).String(),
						Msg:  fmt.Sprintf("%q imported and not used", path),
						Kind: packages.TypeError,
					})
					continue
				}
			}
			if _, err := v.importFromExport(target); err != nil {
				errs = append(errs, packages.Error{
					Pos:  v.fset.Position(spec.Pos()).String(),
					Msg:  fmt.Sprintf("could not import %s", path),
					Kind: packages.TypeError,
				})
			}
		}
	}
	return errs
}

func usedImportsInFile(file *ast.File) map[string]struct{} {
	used := make(map[string]struct{})
	ast.Inspect(file, func(node ast.Node) bool {
		sel, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok || ident.Name == "" {
			return true
		}
		used[ident.Name] = struct{}{}
		return true
	})
	return used
}

func importName(spec *ast.ImportSpec) string {
	if spec == nil || spec.Path == nil {
		return ""
	}
	if spec.Name != nil && spec.Name.Name != "" {
		return spec.Name.Name
	}
	path := strings.Trim(spec.Path.Value, "\"")
	if path == "" {
		return ""
	}
	if slash := strings.LastIndex(path, "/"); slash >= 0 {
		path = path[slash+1:]
	}
	return path
}

func discoverTouchedMetadata(ctx context.Context, req TouchedValidationRequest) (map[string]*packageMeta, error) {
	metas, _, err := loadCustomMeta(ctx, goListRequest{
		WD:       req.WD,
		Env:      req.Env,
		Tags:     req.Tags,
		Patterns: req.Touched,
		NeedDeps: true,
	})
	if err != nil {
		return nil, err
	}
	for _, touched := range req.Touched {
		if _, ok := metas[touched]; !ok {
			return nil, unsupportedError{reason: "missing touched package in metadata"}
		}
	}
	return metas, nil
}

func normalizeImports(imports []string, importMap map[string]string) []string {
	if len(imports) == 0 {
		return nil
	}
	out := make([]string, 0, len(imports))
	for _, imp := range imports {
		if mapped := importMap[imp]; mapped != "" {
			out = append(out, mapped)
			continue
		}
		out = append(out, imp)
	}
	sort.Strings(out)
	return out
}

// metaFiles retains native import fingerprints when discovery intentionally skips compiled files.
func metaFiles(meta *packageMeta) []string {
	if meta == nil {
		return nil
	}
	if len(meta.CompiledGoFiles) > 0 {
		return meta.CompiledGoFiles
	}
	if len(meta.CgoFiles) != 0 {
		return append(append([]string(nil), meta.GoFiles...), meta.CgoFiles...)
	}
	return meta.GoFiles
}

// packageImportsWire reports whether the package directly imports the Wire
// marker package. Such packages may define ProviderSet variables, which need
// their source AST and type information for Wire's object cache.
func packageImportsWire(meta *packageMeta) bool {
	if meta == nil {
		return false
	}
	for _, imp := range meta.Imports {
		if isWireImportPath(imp) {
			return true
		}
		if target := meta.ImportMap[imp]; isWireImportPath(target) {
			return true
		}
	}
	for _, target := range meta.ImportMap {
		if isWireImportPath(target) {
			return true
		}
	}
	return false
}

// isWireImportPath matches both the Google Wire and GoForj Wire marker packages,
// including vendored import paths.
func isWireImportPath(path string) bool {
	const vendorPart = "vendor/"
	if i := strings.LastIndex(path, vendorPart); i != -1 && (i == 0 || path[i-1] == '/') {
		path = path[i+len(vendorPart):]
	}
	return path == "github.com/goforj/wire" || path == "github.com/google/wire"
}

func packageHasProviderSetVar(pkg *types.Package) bool {
	if pkg == nil || pkg.Scope() == nil {
		return false
	}
	for _, name := range pkg.Scope().Names() {
		obj, ok := pkg.Scope().Lookup(name).(*types.Var)
		if ok && isProviderSetTypeForLoader(obj.Type()) {
			return true
		}
	}
	return false
}

func discoverySnapshotForMeta(meta map[string]*packageMeta, complete bool) *DiscoverySnapshot {
	if !complete || len(meta) == 0 {
		return nil
	}
	return &DiscoverySnapshot{meta: meta}
}

func isWorkspacePackage(workspaceRoot, dir string) bool {
	if workspaceRoot == "" || dir == "" {
		return false
	}
	if dir == workspaceRoot {
		return true
	}
	rel, err := filepath.Rel(workspaceRoot, dir)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isLocalSourcePackage(workspaceRoot string, meta *packageMeta) bool {
	if meta == nil {
		return false
	}
	if isWorkspacePackage(workspaceRoot, meta.Dir) {
		return true
	}
	mod := localSourceModule(meta.Module)
	if mod == nil {
		return false
	}
	if mod.Main {
		return true
	}
	return canonicalLoaderPath(mod.Dir) == canonicalLoaderPath(meta.Dir) || isWorkspacePackage(canonicalLoaderPath(mod.Dir), meta.Dir)
}

func localSourceModule(mod *goListModule) *goListModule {
	if mod == nil {
		return nil
	}
	if mod.Replace != nil {
		if local := localSourceModule(mod.Replace); local != nil {
			return local
		}
	}
	if mod.Main && mod.Dir != "" {
		return mod
	}
	if mod.Replace != nil && mod.Replace.Dir != "" {
		return mod.Replace
	}
	return nil
}

func detectModuleRoot(start string) string {
	start = canonicalLoaderPath(start)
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

func canonicalLoaderPath(path string) string {
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	return path
}

func startLoaderCPUProfile(env []string) (func(), error) {
	path := envValue(env, "WIRE_LOADER_CPU_PROFILE")
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	if err := pprof.StartCPUProfile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		pprof.StopCPUProfile()
		_ = f.Close()
	}, nil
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

func newCustomTypedGraphLoader(ctx context.Context, wd string, env []string, fset *token.FileSet, meta map[string]*packageMeta, targets map[string]struct{}, parseFile ParseFileFunc, discoveryDuration time.Duration) *customTypedGraphLoader {
	return &customTypedGraphLoader{
		workspace:        detectModuleRoot(wd),
		ctx:              ctx,
		env:              append([]string(nil), env...),
		fset:             fset,
		meta:             meta,
		targets:          targets,
		parseFile:        parseFile,
		packages:         make(map[string]*packages.Package, len(meta)),
		typesPkgs:        make(map[string]*types.Package, len(meta)),
		importer:         importerpkg.ForCompiler(token.NewFileSet(), "gc", nil),
		loading:          make(map[string]bool, len(meta)),
		isLocalCache:     make(map[string]bool, len(meta)),
		artifactPrefetch: make(map[string]artifactPrefetchEntry, len(meta)),
		stats:            typedLoadStats{discovery: discoveryDuration},
	}
}

func packageStub(fset *token.FileSet, meta *packageMeta) *packages.Package {
	if meta == nil {
		return nil
	}
	return &packages.Package{
		ID:              meta.ImportPath,
		Name:            meta.Name,
		PkgPath:         meta.ImportPath,
		Fset:            fset,
		GoFiles:         append([]string(nil), metaFiles(meta)...),
		CompiledGoFiles: append([]string(nil), metaFiles(meta)...),
		Imports:         make(map[string]*packages.Package),
		ExportFile:      meta.Export,
		Module:          packageModule(meta.Module),
	}
}

// packageModule preserves workspace and replacement identities for downstream source cache invalidation.
func packageModule(mod *goListModule) *packages.Module {
	if mod == nil {
		return nil
	}
	return &packages.Module{
		Path:    mod.Path,
		Version: mod.Version,
		Main:    mod.Main,
		Dir:     mod.Dir,
		GoMod:   mod.GoMod,
		Replace: packageModule(mod.Replace),
	}
}

func packageStubGraphFromMeta(fset *token.FileSet, meta map[string]*packageMeta) map[string]*packages.Package {
	pkgs := make(map[string]*packages.Package, len(meta))
	for path, m := range meta {
		pkgs[path] = packageStub(fset, m)
		appendPackageMetaError(pkgs[path], m)
	}
	for path, m := range meta {
		pkg := pkgs[path]
		for _, imp := range m.Imports {
			target := resolvedImportTarget(m, imp)
			if dep := pkgs[target]; dep != nil {
				pkg.Imports[imp] = dep
			}
		}
	}
	return pkgs
}

func appendPackageMetaError(pkg *packages.Package, meta *packageMeta) bool {
	if pkg == nil || meta == nil || meta.Error == nil || strings.TrimSpace(meta.Error.Err) == "" {
		return false
	}
	pkg.Errors = append(pkg.Errors, packages.Error{
		Pos:  "-",
		Msg:  meta.Error.Err,
		Kind: packages.ListError,
	})
	return true
}

func resolvedImportTarget(meta *packageMeta, importPath string) string {
	if meta == nil {
		return importPath
	}
	if mapped := meta.ImportMap[importPath]; mapped != "" {
		return mapped
	}
	return importPath
}

// typeSizesForEnv returns the type sizes for the target architecture selected
// by the loader environment, falling back to the host architecture.
func typeSizesForEnv(env []string) types.Sizes {
	arch := envValue(env, "GOARCH")
	if arch == "" {
		arch = runtime.GOARCH
	}
	if sizes := types.SizesFor("gc", arch); sizes != nil {
		return sizes
	}
	return types.SizesFor("gc", runtime.GOARCH)
}

// typeGoVersionForMeta returns the module's Go language version in the form
// accepted by types.Config.GoVersion, or "" when no module version is known.
func typeGoVersionForMeta(meta *packageMeta) string {
	if meta == nil || meta.Module == nil {
		return ""
	}
	version := strings.TrimSpace(meta.Module.GoVersion)
	if version == "" {
		return ""
	}
	if strings.HasPrefix(version, "go") {
		return version
	}
	return "go" + version
}

func newTypesInfo() *types.Info {
	return &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Implicits:  make(map[ast.Node]types.Object),
		Scopes:     make(map[ast.Node]*types.Scope),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
}

func parseGoSourceFile(fset *token.FileSet, parseFile ParseFileFunc, name string, src []byte) (*ast.File, error) {
	if parseFile != nil {
		return parseFile(fset, name, src)
	}
	return parser.ParseFile(fset, name, src, parser.AllErrors|parser.ParseComments)
}

func appendParseErrors(errs []packages.Error, name string, err error) []packages.Error {
	switch typed := err.(type) {
	case scanner.ErrorList:
		for _, parseErr := range typed {
			errs = append(errs, packages.Error{
				Pos:  parseErr.Pos.String(),
				Msg:  parseErr.Msg,
				Kind: packages.ParseError,
			})
		}
	default:
		errs = append(errs, packages.Error{Pos: name + ":1", Msg: err.Error(), Kind: packages.ParseError})
	}
	return errs
}

func nonDepRootImportPaths(meta map[string]*packageMeta) []string {
	paths := make([]string, 0, len(meta))
	for _, m := range meta {
		if m == nil || m.DepOnly {
			continue
		}
		paths = append(paths, m.ImportPath)
	}
	sort.Strings(paths)
	return paths
}

func logTypedLoadStats(ctx context.Context, mode string, stats typedLoadStats) {
	prefix := "loader.custom." + mode
	logDuration(ctx, prefix+".read_files.cumulative", stats.read)
	logDuration(ctx, prefix+".parse_files.cumulative", stats.parse)
	logDuration(ctx, prefix+".typecheck.cumulative", stats.typecheck)
	logDuration(ctx, prefix+".read_files.local.cumulative", stats.localRead)
	logDuration(ctx, prefix+".read_files.external.cumulative", stats.externalRead)
	logDuration(ctx, prefix+".parse_files.local.cumulative", stats.localParse)
	logDuration(ctx, prefix+".parse_files.external.cumulative", stats.externalParse)
	logDuration(ctx, prefix+".typecheck.local.cumulative", stats.localTypecheck)
	logDuration(ctx, prefix+".typecheck.external.cumulative", stats.externalTypecheck)
	logDuration(ctx, prefix+".artifact_read", stats.artifactRead)
	logDuration(ctx, prefix+".artifact_path", stats.artifactPath)
	logDuration(ctx, prefix+".artifact_decode", stats.artifactDecode)
	logDuration(ctx, prefix+".artifact_import_link", stats.artifactImportLink)
	logDuration(ctx, prefix+".artifact_write", stats.artifactWrite)
	logDuration(ctx, prefix+".artifact_prefetch.wall", stats.artifactPrefetch)
	logDuration(ctx, prefix+".root_load.wall", stats.rootLoad)
	logDuration(ctx, prefix+".discovery.wall", stats.discovery)
	logInt(ctx, prefix+".artifact_hits", stats.artifactHits)
	logInt(ctx, prefix+".artifact_misses", stats.artifactMisses)
	logInt(ctx, prefix+".artifact_writes", stats.artifactWrites)
}

func touchedPackageStub(fset *token.FileSet, meta *packageMeta) *packages.Package {
	return packageStub(fset, meta)
}

func metadataMatchesFingerprint(pkgPath string, meta map[string]*packageMeta, local []LocalPackageFingerprint) bool {
	for _, fp := range local {
		if fp.PkgPath != pkgPath {
			continue
		}
		pm := meta[pkgPath]
		if pm == nil {
			return false
		}
		want := append([]string(nil), fp.Files...)
		got := append([]string(nil), metaFiles(pm)...)
		sort.Strings(want)
		sort.Strings(got)
		if len(want) != len(got) {
			return false
		}
		for i := range want {
			if filepath.Clean(want[i]) != filepath.Clean(got[i]) {
				return false
			}
		}
		return true
	}
	return true
}
