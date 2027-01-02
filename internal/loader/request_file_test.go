package loader

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
)

// testRequest keeps the graph identity visible on both sides of the index.
func testRequest(path, name string) *CachedRequest[string] {
	return &CachedRequest[string]{path: path, snapshot: &DiscoverySnapshot{
		meta:       map[string]*packageMeta{name: {ImportPath: name, Dir: filepath.Dir(path)}},
		localTypes: declarationBundle{Paths: []string{name}, Data: []byte(name)},
	}}
}

// TestRequestIntegrity exercises the two checksums independently. Reusing
// output must never make damaged types available during an injector edit.
func TestRequestIntegrity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "request.gob")
	file := filepath.Join(dir, "app.go")
	writeTestFile(t, file, "package app\nconst N = 1\n")
	c := testRequest(path, "app")
	c.inputs.Files = []sourceInput{{Path: file, Role: target}}
	if c.inputs.Files[0].check() != regenerate {
		t.Fatal("failed to snapshot input")
	}
	if err := c.Store([]string{"ok"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, g := openRequest[string](path)
	if g.size <= 0 || g.size >= int64(len(data)) {
		t.Fatal("missing graph or index")
	}
	for _, size := range []uint64{0, uint64(len(data)), ^uint64(0)} {
		broken := bytes.Clone(data)
		binary.LittleEndian.PutUint64(broken[len(broken)-8:], size)
		writeTestFile(t, path, string(broken))
		if readRequest[string](path) != nil {
			t.Fatalf("accepted invalid index length %d", size)
		}
	}
	broken := bytes.Clone(data)
	broken[g.size] ^= 1
	writeTestFile(t, path, string(broken))
	if readRequest[string](path) != nil {
		t.Fatal("accepted corrupt index")
	}
	data[0] ^= 1
	writeTestFile(t, path, string(data))
	if hit := readRequest[string](path); hit == nil || !slices.Equal(hit.Results, []string{"ok"}) || hit.snapshot.meta != nil {
		t.Fatal("unchanged output required the package graph")
	}
	writeTestFile(t, file, "package app\nconst N = 2\n")
	if readRequest[string](path) != nil {
		t.Fatal("used a damaged graph after an edit")
	}
}

// TestRequestRefresh remembers a changed dependency until the next type
// check, even when each edit separately preserves the output.
func TestRequestRefresh(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "request.gob")
	file := filepath.Join(dir, "dep.go")
	c := testRequest(path, "dep")
	c.inputs.Files = []sourceInput{{Path: file, Role: dependency}}
	writeTestFile(t, file, "package dep\nfunc New() int { return 0 }\n")
	if c.inputs.Files[0].check() != regenerate {
		t.Fatal("failed to snapshot input")
	}
	if err := c.Store([]string{"ok"}); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"1", "2", "0"} {
		writeTestFile(t, file, "package dep\nfunc New() int { return "+body+" }\n")
		if hit := readRequest[string](path); hit == nil || !slices.Equal(hit.Results, []string{"ok"}) || hit.snapshot.meta != nil {
			t.Fatal("body edit loaded the package graph or lost the result")
		}
		hit, _ := openRequest[string](path)
		if hit == nil || !hit.inputs.Files[0].Changed || hit.inputs.validate() != unchanged {
			t.Fatal("refresh lost the edit or failed to update the fingerprint")
		}
	}
	writeTestFile(t, file, "package dep\nfunc New() bool { return true }\n")
	hit := readRequest[string](path)
	if hit == nil || len(hit.Results) != 0 || hit.snapshot.meta["dep"] == nil || !hit.snapshot.meta["dep"].sourceChanged {
		t.Fatal("signature edit reused stale output or declarations")
	}
}

// TestRequestReplacement forces a writer between opening the index and
// using its graph. A late refresh cannot evict the replacement.
func TestRequestReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "request.gob")
	if err := testRequest(path, "old").Store([]string{"old"}); err != nil {
		t.Fatal(err)
	}
	c, g := openRequest[string](path)
	if c == nil {
		t.Fatal("missing first request")
	}
	if err := testRequest(path, "new").Store([]string{"new"}); err != nil {
		t.Fatal(err)
	}
	if g.load(c.snapshot) || c.publish(c.Results, false, g.copy) == nil {
		t.Fatal("old index accepted a different graph")
	}
	hit, current := openRequest[string](path)
	if hit == nil || !slices.Equal(hit.Results, []string{"new"}) || !current.load(hit.snapshot) || hit.snapshot.meta["new"] == nil {
		t.Fatal("failed refresh replaced a valid request")
	}
}

// TestConcurrentRequestPublication allows misses during replacement but
// forbids combining one writer's output with another writer's types.
func TestConcurrentRequestPublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "request.gob")
	var wg sync.WaitGroup
	for _, name := range []string{"aaa", "bbb", "ccc", "ddd"} {
		wg.Go(func() {
			for range 8 {
				if err := testRequest(path, name).Store([]string{name}); err != nil {
					// Windows may deny a rename while a reader holds the
					// previous file open. The last successful write must stand.
					if op, ok := err.(*os.LinkError); ok && op.Op == "rename" && runtime.GOOS == "windows" {
						continue
					}
					t.Errorf("publish: %v", err)
					return
				}
				c, graph := openRequest[string](path)
				if c == nil || !graph.load(c.snapshot) {
					continue
				}
				if len(c.Results) != 1 || c.snapshot.meta[c.Results[0]] == nil || string(c.snapshot.localTypes.Data) != c.Results[0] {
					t.Error("mixed results and types from two writers")
					return
				}
			}
		})
	}
	wg.Wait()
	c, graph := openRequest[string](path)
	if c == nil || !graph.load(c.snapshot) || len(c.Results) != 1 || c.snapshot.meta[c.Results[0]] == nil {
		t.Fatal("no usable final request")
	}
}

// TestPendingBodyChanges keeps a declaration edit pending across later body
// edits, including edits in a second file in the same package.
func TestPendingBodyChanges(t *testing.T) {
	dir := t.TempDir()
	entry := sourceInput{Path: filepath.Join(dir, "dep.go"), Role: dependency}
	edit := func(signature, body string) {
		t.Helper()
		writeTestFile(t, entry.Path, "package dep\nfunc New() "+signature+" { return "+body+" }\n")
		if entry.check() == rediscover {
			t.Fatal("unexpected change to the package selection")
		}
	}
	edit("int", "1")
	edit("int", "2")
	if !entry.Changed || !entry.BodyOnly {
		t.Fatal("expected a pending body check")
	}
	meta := map[string]*packageMeta{"dep": {Dir: dir}}
	check := func(in discoveryInputs, generated, onlyBody bool) {
		t.Helper()
		in.markChanges(meta, generated)
		if m := meta["dep"]; m.bodyChanged != onlyBody || m.sourceChanged == onlyBody {
			t.Fatalf("body=%t, declarations=%t, want body only=%t", m.bodyChanged, m.sourceChanged, onlyBody)
		}
	}
	in := discoveryInputs{Files: []sourceInput{entry}}
	check(in, true, true)
	check(in, false, false)
	in.Bindings = &nativeInputs{}
	check(in, true, false)
	in.Bindings = nil
	in.Files = append(in.Files, sourceInput{Path: filepath.Join(dir, "other.go"), Changed: true})
	check(in, true, false)
	slices.Reverse(in.Files)
	check(in, true, false)
	edit("bool", "true")
	edit("bool", "false")
	if !entry.Changed || entry.BodyOnly {
		t.Fatal("a later body edit hid the pending signature change")
	}
}
