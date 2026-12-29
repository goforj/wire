package loader

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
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
	TreeDirs  []discoveryTreeDirMeta
	TreeFiles []discoveryFileFingerprint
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
	Root    string
	Missing bool
}

type discoveryTreeDirMeta struct {
	Path        string
	Size        int64
	ModTime     int64
	EntriesHash string
}

const discoveryCacheVersion = 9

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
	packageDirs := make(map[string]bool, len(locals))
	for _, lp := range locals {
		packageDirs[canonicalLoaderPath(lp.Dir)] = true
	}
	treeDirs := make(map[string]discoveryTreeDirMeta)
	treeFiles := make(map[string]discoveryFileFingerprint)
	for _, root := range discoveryWildcardRoots(req, meta) {
		tree, dirs, files, err := buildDiscoveryTree(root, packageDirs)
		if err != nil {
			return nil, err
		}
		entry.Trees = append(entry.Trees, tree)
		for _, dir := range dirs {
			treeDirs[dir.Path] = dir
		}
		for _, file := range files {
			treeFiles[file.Path] = file
		}
	}
	for _, dir := range treeDirs {
		entry.TreeDirs = append(entry.TreeDirs, dir)
	}
	sort.Slice(entry.TreeDirs, func(i, j int) bool { return entry.TreeDirs[i].Path < entry.TreeDirs[j].Path })
	for _, file := range treeFiles {
		entry.TreeFiles = append(entry.TreeFiles, file)
	}
	sort.Slice(entry.TreeFiles, func(i, j int) bool { return entry.TreeFiles[i].Path < entry.TreeFiles[j].Path })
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
		info, err := os.Stat(tree.Root)
		if err != nil && !os.IsNotExist(err) {
			return false
		}
		isDir := err == nil && info.IsDir()
		if tree.Missing == isDir {
			return false
		}
	}
	for _, dir := range entry.TreeDirs {
		if !matchesDiscoveryTreeDir(dir) {
			return false
		}
	}
	for _, file := range entry.TreeFiles {
		if !matchesDiscoveryFingerprint(file) {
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
		"GO111MODULE", "GO386", "GOAMD64", "GOARCH", "GOARM", "GOARM64", "GOEXPERIMENT",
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

func discoveryUserConfigDir(env []string) string {
	switch runtime.GOOS {
	case "windows":
		return envValueFold(env, "AppData")
	case "darwin", "ios":
		home := envValue(env, "HOME")
		if home == "" {
			return ""
		}
		return filepath.Join(home, "Library", "Application Support")
	case "plan9":
		home := envValue(env, "home")
		if home == "" {
			return ""
		}
		return filepath.Join(home, "lib")
	default:
		if xdg := envValue(env, "XDG_CONFIG_HOME"); xdg != "" {
			return xdg
		}
		home := envValue(env, "HOME")
		if home == "" {
			return ""
		}
		return filepath.Join(home, ".config")
	}
}

func envValueFold(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		name, value, ok := strings.Cut(env[i], "=")
		if ok && strings.EqualFold(name, key) {
			return value
		}
	}
	return ""
}

// discoveryGOENVPath mirrors cmd/go's user env-file location without spawning
// the go command on every cache lookup.
func discoveryGOENVPath(req goListRequest) (string, bool) {
	env := effectiveDiscoveryEnv(req.Env)
	if value := envValue(env, "GOENV"); value != "" {
		if value == "off" {
			return "", true
		}
		if !filepath.IsAbs(value) {
			value = filepath.Join(req.WD, value)
		}
		return canonicalLoaderPath(value), false
	}
	dir := discoveryUserConfigDir(env)
	if dir == "" {
		return "", false
	}
	path := filepath.Join(dir, "go", "env")
	if !filepath.IsAbs(path) {
		path = filepath.Join(req.WD, path)
	}
	return canonicalLoaderPath(path), false
}

// discoveryGOENVFingerprint hashes the effective user GOENV file so go env -w
// changes invalidate discovery metadata without running go env on warm hits.
func discoveryGOENVFingerprint(req goListRequest) string {
	path, disabled := discoveryGOENVPath(req)
	if disabled {
		return "off"
	}
	if path == "" {
		return "unresolved"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "missing\x00" + path
		}
		return "error\x00" + path
	}
	sum := sha256.Sum256(data)
	return "file\x00" + path + "\x00" + hex.EncodeToString(sum[:])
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
		if !strings.Contains(pattern, "...") {
			continue
		}
		if root, ok := discoveryPatternRoot(req.WD, pattern); ok {
			add(root)
			hasFilesystemRoot = true
		} else {
			hasImportRoot = true
		}
	}
	if hasImportRoot || !hasFilesystemRoot {
		addModuleRoots()
	}
	out := make([]string, 0, len(roots))
	for root := range roots {
		out = append(out, root)
	}
	return normalizeDiscoveryRoots(out)
}

// discoveryPatternRoot returns the directory that must be scanned for a
// filesystem wildcard pattern. A partial final component such as "./foo..."
// scans its parent directory because Go matches foo, foobar, and similar names.
func discoveryPatternRoot(wd, pattern string) (string, bool) {
	index := strings.Index(pattern, "...")
	if index < 0 {
		return "", false
	}
	if !strings.HasPrefix(pattern, "./") && !strings.HasPrefix(pattern, "../") &&
		!strings.HasPrefix(pattern, "/") && !filepath.IsAbs(pattern) {
		return "", false
	}
	raw := pattern[:index]
	if strings.HasSuffix(raw, "/") {
		root := filepath.FromSlash(strings.TrimSuffix(raw, "/"))
		switch {
		case root == "":
			return string(filepath.Separator), true
		case filepath.IsAbs(root) || strings.HasPrefix(root, string(filepath.Separator)):
			return filepath.Clean(root), true
		default:
			return filepath.Join(wd, root), true
		}
	}
	if filepath.IsAbs(pattern) {
		return filepath.Dir(filepath.Clean(filepath.FromSlash(raw))), true
	}
	if strings.HasPrefix(raw, "/") {
		return filepath.Dir(filepath.FromSlash(raw)), true
	}
	return filepath.Dir(filepath.Join(wd, filepath.FromSlash(raw))), true
}

// normalizeDiscoveryRoots keeps only outermost roots so overlapping wildcard
// patterns are scanned once.
func normalizeDiscoveryRoots(roots []string) []string {
	sort.Slice(roots, func(i, j int) bool {
		if len(roots[i]) != len(roots[j]) {
			return len(roots[i]) < len(roots[j])
		}
		return roots[i] < roots[j]
	})
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		covered := false
		for _, existing := range out {
			rel, err := filepath.Rel(existing, root)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, root)
		}
	}
	sort.Strings(out)
	return out
}

// buildDiscoveryTree records directory metadata and Go-file fingerprints for
// wildcard packages that are not already covered by LocalPkgs. Cache validation
// can then stat directories and check those fingerprints instead of walking
// every file in mixed-language trees.
func buildDiscoveryTree(root string, packageDirs map[string]bool) (discoveryTreeFingerprint, []discoveryTreeDirMeta, []discoveryFileFingerprint, error) {
	root = canonicalLoaderPath(root)
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return discoveryTreeFingerprint{Root: root, Missing: true}, nil, nil, nil
		}
		return discoveryTreeFingerprint{}, nil, nil, fmt.Errorf("stat discovery root %q: %w", root, err)
	}
	if !info.IsDir() {
		return discoveryTreeFingerprint{Root: root, Missing: true}, nil, nil, nil
	}

	var dirs []discoveryTreeDirMeta
	var files []discoveryFileFingerprint
	addDir := func(path string) error {
		canonical := canonicalLoaderPath(path)
		if packageDirs[canonical] {
			return nil
		}
		dirInfo, err := os.Stat(canonical)
		if err != nil {
			return err
		}
		if !dirInfo.IsDir() {
			return nil
		}
		dirs = append(dirs, discoveryTreeDirMeta{
			Path:        canonical,
			Size:        dirInfo.Size(),
			ModTime:     dirInfo.ModTime().UnixNano(),
			EntriesHash: hashDiscoveryDirEntries(canonical),
		})
		return nil
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return addDir(root)
		}
		if d.IsDir() {
			name := d.Name()
			if name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			return addDir(path)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		name := d.Name()
		isGo := strings.HasSuffix(name, ".go")
		if !isGo && name != "go.mod" && name != "go.work" {
			return nil
		}
		dir := canonicalLoaderPath(filepath.Dir(path))
		if isGo && packageDirs[dir] {
			return nil
		}
		if fp, ok := fingerprintDiscoveryFile(path); ok {
			files = append(files, fp)
		}
		return nil
	})
	if err != nil {
		return discoveryTreeFingerprint{}, nil, nil, fmt.Errorf("walk discovery root %q: %w", root, err)
	}
	return discoveryTreeFingerprint{Root: root}, dirs, files, nil
}

func matchesDiscoveryTreeDir(dir discoveryTreeDirMeta) bool {
	info, err := os.Stat(dir.Path)
	if err == nil && info.IsDir() && info.Size() == dir.Size && info.ModTime().UnixNano() == dir.ModTime {
		return true
	}
	if dir.EntriesHash == "" {
		return false
	}
	return hashDiscoveryDirEntries(dir.Path) == dir.EntriesHash
}

func hashDiscoveryDirEntries(path string) string {
	entries, err := os.ReadDir(path)
	if err != nil {
		return ""
	}
	sum := sha256.New()
	for _, entry := range entries {
		sum.Write([]byte(entry.Name()))
		sum.Write([]byte{0})
		if entry.IsDir() {
			sum.Write([]byte{'d'})
		} else {
			sum.Write([]byte{'f'})
		}
		sum.Write([]byte{0})
	}
	return hex.EncodeToString(sum.Sum(nil))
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
		GoEnv        string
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
		GoEnv:        discoveryGOENVFingerprint(req),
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
