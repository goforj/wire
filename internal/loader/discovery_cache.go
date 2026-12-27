package loader

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/goforj/wire/internal/cachepaths"
	"github.com/goforj/wire/internal/cachepolicy"
)

type discoveryCacheEntry struct {
	Version   int
	Meta      map[string]*packageMeta
	Global    []discoveryFileMeta
	LocalPkgs []discoveryLocalPackage
	Trees     []discoveryTreeFingerprint
}

type discoveryLocalPackage struct {
	ImportPath string
	Dir        string
	DirMeta    discoveryDirMeta
	Files      []discoveryFileFingerprint
}

type discoveryFileMeta struct {
	Path        string
	Size        int64
	ModTime     int64
	ContentHash string // sha256 of file content
	IsDir       bool
}

type discoveryDirMeta struct {
	Path    string
	Entries []string
}

type discoveryFileFingerprint struct {
	Path string
	Hash string
}

type discoveryTreeFingerprint struct {
	Root string
	Hash string
}

const discoveryCacheVersion = 7

func readDiscoveryCache(req goListRequest) (map[string]*packageMeta, bool) {
	entry, err := loadDiscoveryCacheEntry(req)
	if err != nil || entry == nil {
		return nil, false
	}
	if !validateDiscoveryCacheEntry(entry) {
		return nil, false
	}
	return entry.Meta, true
}

func buildDiscoveryCacheEntry(req goListRequest, meta map[string]*packageMeta) (*discoveryCacheEntry, error) {
	workspace := detectModuleRoot(req.WD)
	useFileContent := cachepolicy.UseFileContent()
	entry := &discoveryCacheEntry{
		Version: discoveryCacheVersion,
		Meta:    meta,
	}
	for _, name := range discoveryGlobalFiles(req, meta) {
		if fm, ok := statDiscoveryFile(name, useFileContent); ok {
			entry.Global = append(entry.Global, fm)
		}
	}
	locals := make([]discoveryLocalPackage, 0)
	for _, pkg := range meta {
		if pkg == nil || !isLocalSourcePackage(workspace, pkg) {
			continue
		}
		lp := discoveryLocalPackage{
			ImportPath: pkg.ImportPath,
			Dir:        pkg.Dir,
		}
		if fm, ok := statDiscoveryDir(pkg.Dir); ok {
			lp.DirMeta = fm
		}
		for _, name := range discoveryPackageFiles(pkg) {
			if fm, ok := fingerprintDiscoveryFile(name); ok {
				lp.Files = append(lp.Files, fm)
			}
		}
		sort.Slice(lp.Files, func(i, j int) bool { return lp.Files[i].Path < lp.Files[j].Path })
		locals = append(locals, lp)
	}
	sort.Slice(locals, func(i, j int) bool { return locals[i].ImportPath < locals[j].ImportPath })
	entry.LocalPkgs = locals
	for _, root := range discoveryWildcardRoots(req, meta) {
		hash, ok := fingerprintDiscoveryTree(root)
		if !ok {
			return nil, fmt.Errorf("fingerprint discovery root %q", root)
		}
		entry.Trees = append(entry.Trees, discoveryTreeFingerprint{Root: root, Hash: hash})
	}
	return entry, nil
}

func validateDiscoveryCacheEntry(entry *discoveryCacheEntry) bool {
	if entry == nil || entry.Version != discoveryCacheVersion {
		return false
	}
	useFileContent := cachepolicy.UseFileContent()
	for _, fm := range entry.Global {
		if !matchesDiscoveryFile(fm, useFileContent) {
			return false
		}
	}
	for _, lp := range entry.LocalPkgs {
		if !matchesDiscoveryDir(lp.DirMeta) {
			return false
		}
		for _, fm := range lp.Files {
			if !matchesDiscoveryFingerprint(fm) {
				return false
			}
		}
	}
	for _, tree := range entry.Trees {
		hash, ok := fingerprintDiscoveryTree(tree.Root)
		if !ok || hash != tree.Hash {
			return false
		}
	}
	return true
}

func discoveryPackageFiles(meta *packageMeta) []string {
	names := append(append([]string(nil), metaFiles(meta)...), meta.IgnoredGoFiles...)
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		if len(out) == 0 || out[len(out)-1] != name {
			out = append(out, name)
		}
	}
	return out
}

func effectiveDiscoveryEnv(env []string) []string {
	if len(env) == 0 {
		return os.Environ()
	}
	return env
}

func discoveryEnvValue(env []string, key string) string {
	value := envValue(env, key)
	switch key {
	case "GOOS":
		if value == "" {
			return runtime.GOOS
		}
	case "GOARCH":
		if value == "" {
			return runtime.GOARCH
		}
	case "GOWORK":
		if value == "auto" {
			return ""
		}
	}
	return value
}

// discoveryEnvFingerprint captures the Go environment variables that affect
// package discovery so a cache entry is not reused across different targets.
func discoveryEnvFingerprint(env []string) string {
	env = effectiveDiscoveryEnv(env)
	keys := []string{
		"GO111MODULE", "GO386", "GOAMD64", "GOARCH", "GOARM", "GOEXPERIMENT",
		"GOFLAGS", "GOMIPS", "GOMIPS64", "GOMODCACHE", "GOOS", "GOPATH",
		"GOPPC64", "GORISCV64", "GOROOT", "GOTOOLCHAIN", "GOWASM", "GOWORK",
		"CGO_ENABLED", "GOENV",
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, key := range keys {
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(discoveryEnvValue(env, key))
		b.WriteByte(0)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// findDiscoveryGoWork mirrors the go command's workspace-file discovery.
func findDiscoveryGoWork(req goListRequest) string {
	env := effectiveDiscoveryEnv(req.Env)
	if value := envValue(env, "GOWORK"); value != "" && value != "auto" {
		if value == "off" {
			return ""
		}
		path := value
		if !filepath.IsAbs(path) {
			path = filepath.Join(req.WD, path)
		}
		return canonicalLoaderPath(path)
	}
	dir := canonicalLoaderPath(req.WD)
	for {
		candidate := filepath.Join(dir, "go.work")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return canonicalLoaderPath(candidate)
		}
		next := filepath.Dir(dir)
		if next == dir {
			return ""
		}
		dir = next
	}
}

func localModuleDirs(meta map[string]*packageMeta) []string {
	dirs := make(map[string]struct{})
	for _, pkg := range meta {
		if pkg == nil || pkg.Module == nil {
			continue
		}
		mod := pkg.Module
		if mod.Main && mod.Dir != "" {
			dirs[canonicalLoaderPath(mod.Dir)] = struct{}{}
		}
		if mod.Replace != nil && mod.Replace.Version == "" && mod.Replace.Dir != "" {
			dirs[canonicalLoaderPath(mod.Replace.Dir)] = struct{}{}
		}
	}
	out := make([]string, 0, len(dirs))
	for dir := range dirs {
		out = append(out, dir)
	}
	sort.Strings(out)
	return out
}

func discoveryGlobalFiles(req goListRequest, meta map[string]*packageMeta) []string {
	files := make(map[string]struct{})
	add := func(path string) {
		if strings.TrimSpace(path) == "" {
			return
		}
		files[canonicalLoaderPath(path)] = struct{}{}
	}
	roots := []string{req.WD, detectModuleRoot(req.WD)}
	roots = append(roots, localModuleDirs(meta)...)
	if goWork := findDiscoveryGoWork(req); goWork != "" {
		add(goWork)
		add(filepath.Join(filepath.Dir(goWork), "go.work.sum"))
		roots = append(roots, filepath.Dir(goWork))
	}
	for _, root := range roots {
		for _, name := range []string{"go.mod", "go.sum", "go.work", "go.work.sum"} {
			add(filepath.Join(root, name))
		}
	}
	for _, pkg := range meta {
		if pkg == nil || pkg.Module == nil {
			continue
		}
		mod := pkg.Module
		if !mod.Main && !(mod.Replace != nil && mod.Replace.Version == "" && mod.Replace.Dir != "") {
			continue
		}
		if mod.GoMod != "" {
			add(mod.GoMod)
			add(filepath.Join(filepath.Dir(mod.GoMod), "go.sum"))
		}
		if mod.Replace != nil && mod.Replace.GoMod != "" {
			add(mod.Replace.GoMod)
			add(filepath.Join(filepath.Dir(mod.Replace.GoMod), "go.sum"))
		}
	}
	out := make([]string, 0, len(files))
	for path := range files {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

func discoveryHasWildcard(patterns []string) bool {
	for _, pattern := range patterns {
		if strings.Contains(pattern, "...") {
			return true
		}
	}
	return false
}

func discoveryWildcardRoots(req goListRequest, meta map[string]*packageMeta) []string {
	if !discoveryHasWildcard(req.Patterns) {
		return nil
	}
	roots := make(map[string]struct{})
	add := func(path string) {
		if strings.TrimSpace(path) == "" {
			return
		}
		roots[canonicalLoaderPath(path)] = struct{}{}
	}
	addModuleRoots := func() {
		add(req.WD)
		add(detectModuleRoot(req.WD))
		for _, dir := range localModuleDirs(meta) {
			add(dir)
		}
		if goWork := findDiscoveryGoWork(req); goWork != "" {
			add(filepath.Dir(goWork))
		}
	}
	hasFilesystemRoot := false
	hasImportRoot := false
	for _, pattern := range req.Patterns {
		index := strings.Index(pattern, "...")
		if index < 0 {
			continue
		}
		if !strings.HasPrefix(pattern, "./") && !strings.HasPrefix(pattern, "../") &&
			!strings.HasPrefix(pattern, "/") && !filepath.IsAbs(pattern) {
			hasImportRoot = true
			continue
		}
		prefix := strings.TrimSuffix(pattern[:index], "/")
		if prefix == "" || prefix == "." {
			add(req.WD)
			hasFilesystemRoot = true
		} else if filepath.IsAbs(prefix) {
			add(prefix)
			hasFilesystemRoot = true
		} else if strings.HasPrefix(pattern, "./") || strings.HasPrefix(pattern, "../") {
			add(filepath.Join(req.WD, filepath.FromSlash(prefix)))
			hasFilesystemRoot = true
		}
	}
	if hasImportRoot || !hasFilesystemRoot {
		addModuleRoots()
	}
	out := make([]string, 0, len(roots))
	for root := range roots {
		out = append(out, root)
	}
	sort.Strings(out)
	return out
}

// fingerprintDiscoveryTree detects packages added or removed under a wildcard
// pattern without hashing file contents.
func fingerprintDiscoveryTree(root string) (string, bool) {
	root = canonicalLoaderPath(root)
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return "", false
	}
	sum := sha256.New()
	err = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if info.IsDir() {
			name := info.Name()
			if name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		name := info.Name()
		if !strings.HasSuffix(name, ".go") && name != "go.mod" && name != "go.work" {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		sum.Write([]byte(filepath.ToSlash(rel)))
		sum.Write([]byte{0})
		return nil
	})
	if err != nil {
		return "", false
	}
	return hex.EncodeToString(sum.Sum(nil)), true
}

const discoveryCacheDirEnv = cachepaths.DiscoveryCacheDirEnv

func discoveryCachePath(req goListRequest) (string, error) {
	dir, err := cachepaths.Dir(req.Env, discoveryCacheDirEnv, "discovery-cache")
	if err != nil {
		return "", err
	}
	sumReq := struct {
		Version      int
		CacheMode    string
		WD           string
		Tags         string
		Patterns     []string
		NeedDeps     bool
		SkipCompiled bool
		Go           string
		Env          string
		GoWork       string
	}{
		Version:      discoveryCacheVersion,
		CacheMode:    cachepolicy.ModeLabel(),
		WD:           canonicalLoaderPath(req.WD),
		Tags:         req.Tags,
		Patterns:     append([]string(nil), req.Patterns...),
		NeedDeps:     req.NeedDeps,
		SkipCompiled: req.SkipCompiled,
		Go:           runtime.Version(),
		Env:          discoveryEnvFingerprint(req.Env),
		GoWork:       findDiscoveryGoWork(req),
	}
	key, err := hashGob(sumReq)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, key+".gob"), nil
}

func loadDiscoveryCacheEntry(req goListRequest) (*discoveryCacheEntry, error) {
	path, err := discoveryCachePath(req)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var entry discoveryCacheEntry
	if err := gob.NewDecoder(f).Decode(&entry); err != nil {
		return nil, err
	}
	return &entry, nil
}

func saveDiscoveryCacheEntry(req goListRequest, entry *discoveryCacheEntry) error {
	path, err := discoveryCachePath(req)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return gob.NewEncoder(f).Encode(entry)
}

func statDiscoveryFile(path string, useFileContent bool) (discoveryFileMeta, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return discoveryFileMeta{}, false
	}
	h := ""
	if !info.IsDir() && useFileContent {
		var err error
		h, err = hashFileContent(path)
		if err != nil {
			return discoveryFileMeta{}, false
		}
	}
	return discoveryFileMeta{
		Path:        canonicalLoaderPath(path),
		Size:        info.Size(),
		ModTime:     info.ModTime().UnixNano(),
		ContentHash: h,
		IsDir:       info.IsDir(),
	}, true
}

func matchesDiscoveryFile(fm discoveryFileMeta, useFileContent bool) bool {
	cur, ok := statDiscoveryFile(fm.Path, useFileContent)
	if !ok {
		return false
	}
	if cur.IsDir != fm.IsDir {
		return false
	}
	if useFileContent {
		return cur.ContentHash == fm.ContentHash
	}
	return cur.Size == fm.Size && cur.ModTime == fm.ModTime
}

func statDiscoveryDir(path string) (discoveryDirMeta, bool) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return discoveryDirMeta{}, false
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return discoveryDirMeta{
		Path:    canonicalLoaderPath(path),
		Entries: names,
	}, true
}

func matchesDiscoveryDir(dm discoveryDirMeta) bool {
	cur, ok := statDiscoveryDir(dm.Path)
	if !ok {
		return false
	}
	if len(cur.Entries) != len(dm.Entries) {
		return false
	}
	for i := range cur.Entries {
		if cur.Entries[i] != dm.Entries[i] {
			return false
		}
	}
	return true
}

func fingerprintDiscoveryFile(path string) (discoveryFileFingerprint, bool) {
	src, err := os.ReadFile(path)
	if err != nil {
		return discoveryFileFingerprint{}, false
	}
	sum := sha256.New()
	sum.Write([]byte(filepath.Base(path)))
	sum.Write([]byte{0})
	file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ImportsOnly|parser.ParseComments)
	if err != nil {
		sum.Write(src)
		return discoveryFileFingerprint{
			Path: canonicalLoaderPath(path),
			Hash: hex.EncodeToString(sum.Sum(nil)),
		}, true
	}
	if offset := int(file.Package) - 1; offset > 0 && offset <= len(src) {
		sum.Write(src[:offset])
	}
	sum.Write([]byte(file.Name.Name))
	sum.Write([]byte{0})
	for _, imp := range file.Imports {
		if imp.Name != nil {
			sum.Write([]byte(imp.Name.Name))
		}
		sum.Write([]byte{0})
		sum.Write([]byte(imp.Path.Value))
		sum.Write([]byte{0})
	}
	return discoveryFileFingerprint{
		Path: canonicalLoaderPath(path),
		Hash: hex.EncodeToString(sum.Sum(nil)),
	}, true
}

func matchesDiscoveryFingerprint(fp discoveryFileFingerprint) bool {
	cur, ok := fingerprintDiscoveryFile(fp.Path)
	if !ok {
		return false
	}
	return cur.Hash == fp.Hash
}

func hashGob(v interface{}) (string, error) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(v); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:]), nil
}
