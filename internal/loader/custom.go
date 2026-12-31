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
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"go/version"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/semver"
	"golang.org/x/tools/go/packages"
)

type unsupportedError struct {
	reason string
}

func (e unsupportedError) Error() string { return e.reason }

// packageMeta preserves Go's file classification so native sources cannot disappear during cached discovery.
type packageMeta struct {
	sourceChanged bool
	// ImportDir preserves the path Go selected when Dir resolves through a symlink.
	ImportDir string `json:"-"`
	// Declarations holds the checked API of a direct import on a cached edit.
	Declarations    []byte `json:"-"`
	ImportPath      string
	Name            string
	Dir             string
	DepOnly         bool
	Export          string
	GoFiles         []string
	CgoFiles        []string
	SwigFiles       []string
	SwigCXXFiles    []string
	CompiledGoFiles []string
	Imports         []string
	ImportMap       map[string]string
	Module          *goListModule
	Error           *goListError
}

// needsGeneratedGo reports whether checking this package requires Go's
// translation of a native binding into Go declarations.
func (m *packageMeta) needsGeneratedGo() bool {
	return len(m.CgoFiles)+len(m.SwigFiles)+len(m.SwigCXXFiles) > 0
}

type goListModule struct {
	Path      string
	Version   string
	Main      bool
	Dir       string
	GoMod     string
	GoVersion string
	Replace   *goListModule
}

type goListError struct {
	Pos string
	Err string
}

type customTypedGraphLoader struct {
	activeGo         func() string
	discovery        *DiscoverySnapshot
	source           map[string]bool
	sizes            types.Sizes
	requiredSource   map[string]bool
	workspace        string
	ctx              context.Context
	env              []string
	fset             *token.FileSet
	meta             map[string]*packageMeta
	parseFile        ParseFileFunc
	packages         map[string]*packages.Package
	typesPkgs        map[string]*types.Package
	reusable         map[string]*types.Package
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

// loadPackagesCustom shares package selection and type identity between
// declaration analysis and the explicitly selected custom mode.
func loadPackagesCustom(ctx context.Context, req PackageLoadRequest, declarations bool) (*PackageLoadResult, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var meta map[string]*packageMeta
	if req.Discovery != nil {
		meta = req.Discovery.meta
		// A caller switching to explicit custom mode needs the imports
		// omitted from a declaration-only selection.
		if !declarations && req.Discovery.sourceOnly {
			req.Discovery.stale.Store(true)
			req.Discovery = nil
			meta = nil
		}
	}
	if meta == nil {
		var err error
		meta, err = runGoList(ctx, goListRequest{
			WD: req.WD, Env: req.Env, Tags: req.Tags, Patterns: req.Patterns,
			SkipCompiled: declarations, Fresh: req.FreshDiscovery,
			sourceOnly: declarations,
		})
		if err != nil {
			return nil, err
		}
	}
	paths := nonDepRootImportPaths(meta)
	if declarations && len(meta) == 0 {
		// Go returns no records for an unmatched wildcard. A missing
		// explicit target instead has a record with a package error.
		return &PackageLoadResult{Backend: ModeCustom, Discovery: req.Discovery}, nil
	}
	if len(paths) == 0 {
		return nil, unsupportedError{reason: "no root packages from metadata"}
	}
	l := newCustomTypedGraphLoader(ctx, req, meta)
	l.stats.discovery = time.Since(start)
	stage := "typed"
	if declarations {
		stage = "declarations"
		sizes, err := targetSizes(ctx, req)
		if err != nil {
			return nil, err
		}
		l.sizes = sizes
		if err := l.useDeclarations(req); err != nil {
			return nil, err
		}
	} else {
		for _, pkg := range meta {
			if pkg.needsGeneratedGo() && (!pkg.DepOnly || isLocalSourcePackage(l.workspace, pkg)) {
				return nil, unsupportedError{reason: "local cgo source requires the native Go package loader"}
			}
		}
		start := time.Now()
		l.prefetchArtifacts()
		l.stats.artifactPrefetch = time.Since(start)
	}
	start = time.Now()
	roots := make([]*packages.Package, 0, len(paths))
	hinted := false
	for _, path := range paths {
		// Cached ordinary roots still need an output slot for wildcards.
		if declarations && !l.source[path] {
			roots = append(roots, packageStub(l.fset, meta[path]))
			continue
		}
		root, err := l.loadPackage(path)
		if err != nil {
			return nil, err
		}
		if declarations && !hinted && len(root.Errors) > 0 {
			first := &root.Errors[0]
			if first.Kind == packages.ParseError || first.Kind == packages.TypeError {
				hinted = true
				if hint := l.rebuildHint(); hint != "" {
					first.Msg += "\n" + hint
				}
			}
		}
		roots = append(roots, root)
	}
	if len(l.reusable) > 0 {
		l.saveDeclarations(req.Discovery)
	}
	l.stats.rootLoad = time.Since(start)
	logTypedLoadStats(ctx, stage, l.stats)
	if req.Discovery == nil {
		req.Discovery = &DiscoverySnapshot{meta: meta, sourceOnly: declarations}
	}
	return &PackageLoadResult{
		Packages:  roots,
		Backend:   ModeCustom,
		Discovery: req.Discovery,
	}, nil
}

// loadPackage shares one types.Package per import path across the request.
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
	isTarget := !meta.DepOnly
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
	if l.source != nil && !l.source[path] {
		// All imports share one importer so aliases, generics and method sets keep their identities.
		typed, err := l.importDeclarations(path)
		if err != nil {
			return nil, fmt.Errorf("import declarations for %s: %w", path, err)
		}
		pkg.Types = typed
		return pkg, nil
	}
	// Ordinary imports rarely need expression maps. Keep them when Wire
	// follows a provider variable back to its initializer.
	needFullState := packageImportsWire(meta) || l.requiredSource[path] || isTarget && !isLocal || l.source == nil && isLocal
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
		if l.source != nil {
			return nil, unsupportedError{reason: "no readable source for " + path}
		}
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
			Sizes: l.sizes,
			// Even an immutable module can be a target with wire.Build calls.
			IgnoreFuncBodies: !isLocal && !isTarget,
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
				if issue, ok := err.(types.Error); ok && isTarget {
					pkg.TypeErrors = append(pkg.TypeErrors, issue)
				}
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
	// Prefer the checker's precise source location when discovery and
	// parsing diagnose the same file. Go alone enforces import visibility.
	if l.source != nil && len(pkg.Errors) == 0 {
		appendPackageMetaError(pkg, meta)
	}
	if l.source != nil && len(pkg.Errors) > 0 {
		// Wire reports root diagnostics. A broken import may still expose
		// types to its caller, but cannot authorize a reusable result.
		if l.discovery != nil && (!isTarget || !checkedTypeErrors(pkg, meta)) {
			l.discovery.stale.Store(true)
		}
		return pkg, nil
	}
	if l.reusable != nil && !needFullState && !isWireImportPath(path) && meta.Export == "" && l.canReuseImports(meta) {
		l.reusable[path] = tpkg
	}
	if needFullState && !isLocal {
		artifact = artifactPolicy{}
	}
	if artifact.write && len(pkg.Errors) == 0 {
		_ = l.writeArtifact(meta, tpkg, isLocal)
	}
	return pkg, nil
}

// checkedTypeErrors distinguishes errors in a fully checked injector from
// secondary failures caused by a missing or incomplete import.
func checkedTypeErrors(pkg *packages.Package, meta *packageMeta) bool {
	if len(pkg.Errors) != len(pkg.TypeErrors) {
		return false
	}
	for _, path := range meta.Imports {
		if path == "unsafe" {
			continue
		}
		dep := pkg.Imports[path]
		if dep == nil || dep.Types == nil || !dep.Types.Complete() || len(dep.Errors) != 0 {
			return false
		}
	}
	return true
}

func (l *customTypedGraphLoader) artifactPolicy(meta *packageMeta, isTarget, isLocal bool) artifactPolicy {
	if l.source != nil || l.requiredSource[meta.ImportPath] || !loaderArtifactEnabled(l.env) || isTarget {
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
	// Go can select a file by a newer release tag even when the embedded
	// checker understands all its declarations. Still check the source itself.
	if l.source != nil {
		for _, file := range files {
			if file.GoVersion == "" || version.Compare(file.GoVersion, runtime.Version()) <= 0 {
				continue
			}
			if version.Compare(file.GoVersion, l.activeGo()) <= 0 {
				file.GoVersion = ""
			}
		}
	}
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
		isTarget := !meta.DepOnly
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

func (l *customTypedGraphLoader) parseFiles(names []string, isLocal bool) ([]*ast.File, []packages.Error) {
	files := make([]*ast.File, 0, len(names))
	var errs []packages.Error
	for _, name := range names {
		readStart := time.Now()
		src, err := l.discovery.readSource(name)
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

// isLocalSourcePackage keeps source checks and cache invalidation in sync
// for packages that can change independently of their module version.
func isLocalSourcePackage(workspaceRoot string, meta *packageMeta) bool {
	if meta == nil {
		return false
	}
	if isWorkspacePackage(workspaceRoot, meta.Dir) {
		return true
	}
	// Go leaves the module directory empty for vendored packages. A workspace
	// can share a vendor tree above the module containing the injector.
	if mod := meta.Module; mod != nil && mod.Version != "" && mod.Dir == "" {
		return true
	}
	mod := localSourceModule(meta.Module)
	if mod == nil {
		return false
	}
	if meta.ImportDir != "" && isWorkspacePackage(mod.Dir, meta.ImportDir) {
		return true
	}
	return isWorkspacePackage(canonicalLoaderPath(mod.Dir), meta.Dir)
}

func localSourceModule(mod *goListModule) *goListModule {
	if mod == nil {
		return nil
	}
	if mod.Replace != nil && mod.Replace.Dir != "" && mod.Replace.Version == "" {
		return mod.Replace
	}
	if mod.Main && mod.Dir != "" {
		return mod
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

func envValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		name, value, ok := strings.Cut(env[i], "=")
		if ok && name == key {
			return value
		}
	}
	return ""
}

// newCustomTypedGraphLoader scopes the type checker and its mutable maps to a single request.
func newCustomTypedGraphLoader(ctx context.Context, req PackageLoadRequest, meta map[string]*packageMeta) *customTypedGraphLoader {
	if req.Fset == nil {
		req.Fset = token.NewFileSet()
	}
	return &customTypedGraphLoader{
		// Most requests never need a version query. Dependency workers
		// that encounter newer release tags share the same answer.
		activeGo: sync.OnceValue(func() string {
			out, err := goCommand(ctx, goListRequest{WD: req.WD, Env: req.Env}, "env", "GOVERSION").Output()
			if err != nil {
				return ""
			}
			return strings.TrimSpace(string(out))
		}),
		sizes:            types.SizesFor("gc", runtime.GOARCH),
		discovery:        req.Discovery,
		workspace:        detectModuleRoot(req.WD),
		requiredSource:   req.SourcePackages,
		ctx:              ctx,
		env:              req.Env,
		fset:             req.Fset,
		meta:             meta,
		parseFile:        req.ParseFile,
		packages:         make(map[string]*packages.Package, len(meta)),
		typesPkgs:        make(map[string]*types.Package, len(meta)),
		loading:          make(map[string]bool),
		isLocalCache:     make(map[string]bool),
		artifactPrefetch: make(map[string]artifactPrefetchEntry),
	}
}

// rebuildHint distinguishes the checker linked into Wire from the Go command
// selected by the project. Patch releases share a language version.
func (l *customTypedGraphLoader) rebuildHint() string {
	active := l.activeGo()
	if version.Compare(version.Lang(active), version.Lang(runtime.Version())) <= 0 {
		return ""
	}
	info, _ := debug.ReadBuildInfo()
	return rebuildMessage(runtime.Version(), active, info)
}

// rebuildMessage pins the installed release so rebuilding Wire with a newer
// compiler cannot silently change which generator the project uses.
func rebuildMessage(built, active string, info *debug.BuildInfo) string {
	msg := fmt.Sprintf("Wire was built with %s. This project uses %s.\nFor newer Go syntax, rebuild Wire with the project's toolchain.", built, active)
	const command = "github.com/goforj/wire/cmd/wire"
	if info == nil || info.Path != command || !semver.IsValid(info.Main.Version) ||
		strings.HasSuffix(info.Main.Version, "+dirty") || strings.Contains(active, "-") {
		return msg
	}
	install := "go install " + command + "@" + info.Main.Version
	if runtime.GOOS == "windows" {
		return msg + "\n" + `cmd /c "set GOTOOLCHAIN=` + active + "&& " + install + `"`
	}
	return msg + "\nGOTOOLCHAIN=" + active + " " + install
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
		GoFiles:         append([]string(nil), meta.GoFiles...),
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

// appendPackageMetaError keeps Go's diagnostic for a package without usable source.
func appendPackageMetaError(pkg *packages.Package, meta *packageMeta) {
	if meta.Error != nil && strings.TrimSpace(meta.Error.Err) != "" {
		pkg.Errors = append(pkg.Errors, meta.Error.diagnostic())
	}
}

// diagnostic preserves the location reported by Go. Native tools can also
// supply a multiline error with its own trailing newline.
func (e *goListError) diagnostic() packages.Error {
	pos := e.Pos
	if pos == "" {
		pos = "-"
	}
	return packages.Error{Pos: pos, Msg: strings.TrimRight(e.Err, "\r\n"), Kind: packages.ListError}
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

// parseGoSourceFile leaves name resolution to go/types so the parser does not
// allocate a second, incomplete object graph for each file.
func parseGoSourceFile(fset *token.FileSet, parseFile ParseFileFunc, name string, src []byte) (*ast.File, error) {
	if parseFile != nil {
		return parseFile(fset, name, src)
	}
	return parser.ParseFile(fset, name, src, parser.ParseComments|parser.SkipObjectResolution)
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
