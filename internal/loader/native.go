package loader

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// nativeInputs links Go's generated bindings to the package files that
// produced them. Cleaning the Go build cache also invalidates this entry.
type nativeInputs struct {
	Local     map[string]bool
	Files     []string
	Generated []string
	Version   string
	CC        string
	Digest    string
}

// captureBindings records the inputs before cgo runs and again when it
// returns the generated files. Unrecognized build modes stay uncached.
func (in *discoveryInputs) captureBindings(ctx context.Context, req goListRequest, meta map[string]*packageMeta) bool {
	cc := req.active.CC
	if req.active.launcher || strings.Contains(req.active.GOFLAGS, "-a") || strings.Contains(envValue(req.Env, "GODEBUG"), "gocacheverify=1") {
		return false
	}
	version := cCompilerVersion(ctx, req, cc)
	if version == "" {
		return false
	}
	root := detectModuleRoot(req.WD)
	// Go can add runtime/cgo when it compiles a source-only selection.
	b := &nativeInputs{
		Local: map[string]bool{filepath.Join(req.active.GOROOT, "src", "runtime", "cgo"): false},
		CC:    cc, Version: version,
	}
	for _, m := range meta {
		if m == nil || m.Error != nil || len(m.SwigFiles)+len(m.SwigCXXFiles) > 0 {
			return false
		}
		if !m.needsGeneratedGo() {
			continue
		}
		// Foreign package configuration and embedded inputs can live
		// outside the package directory. Let Go resolve them each time.
		if len(m.CgoPkgConfig)+len(m.EmbedPatterns) != 0 {
			return false
		}
		local := !m.DepOnly || isLocalSourcePackage(root, m)
		b.Local[m.Dir] = local
		if local {
			b.Files = append(b.Files, m.CgoFiles...)
			b.Files = append(b.Files, m.GoFiles...)
		}
		for _, path := range m.CompiledGoFiles {
			if !slices.Contains(m.GoFiles, path) {
				b.Generated = append(b.Generated, path)
			}
		}
	}
	slices.Sort(b.Files)
	b.Digest = b.digest()
	in.Bindings = b
	return b.Digest != ""
}

// cCompilerVersion checks the release line Go uses for its C compiler ID.
// A driver can select another compiler without changing its own executable.
// Only run known compiler names, even when reading a saved request.
func cCompilerVersion(ctx context.Context, req goListRequest, name string) string {
	if (name != "gcc" && name != "clang" && name != "cc") || envValue(req.Env, "PATH") != os.Getenv("PATH") {
		return ""
	}
	cmd := exec.CommandContext(ctx, name, "-###", "-x", "c", "-c", "-")
	cmd.Dir = req.WD
	cmd.Env = append(slices.Clip(req.Env), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ""
	}
	return compilerRelease(string(out))
}

// compilerRelease skips configuration banners and temporary assembler paths.
// Experimental drivers need a build ID that only Go can reliably select.
func compilerRelease(report string) string {
	for line := range strings.Lines(report) {
		fields := strings.Fields(line)
		for i, field := range fields {
			if strings.HasSuffix(field, ":") {
				break
			}
			if field != "version" || i+1 == len(fields) || fields[i+1][0] < '0' || fields[i+1][0] > '9' {
				continue
			}
			if strings.Contains(line, "experimental") {
				return ""
			}
			return strings.TrimSuffix(line, "\n")
		}
	}
	return ""
}

// sameSources requires a pre-build fingerprint for each native package.
// A save can introduce a second binding while Go selects the first one.
func (b *nativeInputs) sameSources(previous *nativeInputs) bool {
	return b == nil || previous != nil && b.Version == previous.Version &&
		maps.Equal(b.Local, previous.Local) && slices.Equal(b.Files, previous.Files)
}

// digest reads the contents of native package inputs. A save can preserve
// both the timestamp and length of a header that changes a provider type.
func (b *nativeInputs) digest() string {
	cc, err := exec.LookPath(b.CC)
	if err != nil {
		return ""
	}
	sum := sha256.New()
	if hashMetaFiles(sum, []string{canonicalLoaderPath(cc)}, false) != nil ||
		hashMetaFiles(sum, b.Files, true) != nil || hashMetaFiles(sum, b.Generated, true) != nil {
		return ""
	}
	buf := make([]byte, 32<<10)
	for _, dir := range slices.Sorted(maps.Keys(b.Local)) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return ""
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				continue
			}
			switch filepath.Ext(name) {
			case ".go":
				// Active local files are listed explicitly. The generator can create
				// a new, excluded wire_gen.go after the cache is written.
				if b.Local[dir] || strings.HasSuffix(name, "_test.go") {
					continue
				}
			case ".c", ".m", ".h", ".hh", ".hpp", ".hxx", ".s", ".S", ".sx", ".syso":
			case ".cc", ".cpp", ".cxx", ".f", ".F", ".for", ".f90", ".swig", ".swigcxx":
				return ""
			default:
				continue
			}
			if !e.Type().IsRegular() || hashNativeInput(sum, filepath.Join(dir, name), buf) != nil {
				return ""
			}
		}
	}
	return string(sum.Sum(nil))
}

// hashNativeInput streams large C sources such as SQLite through the same
// buffer as the other files in the package. Keep hashMetaFiles' framing.
func hashNativeInput(sum io.Writer, path string, buf []byte) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	// Hide File.WriteTo so io.CopyBuffer uses the shared scratch space.
	if _, err := io.CopyBuffer(h, struct{ io.Reader }{f}, buf); err != nil {
		return err
	}
	_, err = fmt.Fprintf(sum, "%s\n%x\n", path, h.Sum(nil))
	return err
}
