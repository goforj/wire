package loader

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"io"
	"math"
	"os"
)

// requestGraph points to the large, rarely needed part of a request. The
// file holds the graph followed by a small index, its checksum and its
// length. The index binds the graph digest to the inputs and output so a
// concurrent replacement can never supply types from another selection.
type requestGraph struct {
	path   string
	file   os.FileInfo
	size   int64
	digest [sha256.Size]byte
}

// openRequest verifies only the index. Unchanged runs never read the graph.
func openRequest[T any](path string) (*CachedRequest[T], requestGraph) {
	if path == "" {
		return nil, requestGraph{}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, requestGraph{}
	}
	defer f.Close()
	var footer [sha256.Size + 8]byte
	info, err := f.Stat()
	if err != nil || info.Size() < int64(len(footer)) {
		return nil, requestGraph{}
	}
	end := info.Size() - int64(len(footer))
	if _, err := f.ReadAt(footer[:], end); err != nil {
		return nil, requestGraph{}
	}
	size := binary.LittleEndian.Uint64(footer[sha256.Size:])
	if size == 0 || size >= uint64(end) || size > math.MaxInt {
		return nil, requestGraph{}
	}
	g := requestGraph{path: path, file: info, size: end - int64(size)}
	data := make([]byte, size)
	if _, err := f.ReadAt(data, g.size); err != nil {
		return nil, requestGraph{}
	}
	if sum := sha256.Sum256(data); !bytes.Equal(sum[:], footer[:sha256.Size]) {
		return nil, requestGraph{}
	}
	c := &CachedRequest[T]{path: path, snapshot: &DiscoverySnapshot{}}
	dec := gob.NewDecoder(bytes.NewReader(data))
	if dec.Decode(&c.inputs) != nil || dec.Decode(&c.Results) != nil || dec.Decode(&g.digest) != nil {
		return nil, requestGraph{}
	}
	return c, g
}

// load rejects a damaged or replaced graph before passing any bytes to gob.
func (g requestGraph) load(snapshot *DiscoverySnapshot) bool {
	data, err := os.ReadFile(g.path)
	if err != nil || int64(len(data)) < g.size || sha256.Sum256(data[:g.size]) != g.digest {
		return false
	}
	dec := gob.NewDecoder(bytes.NewReader(data[:g.size]))
	return dec.Decode(&snapshot.meta) == nil && len(snapshot.meta) > 0 && dec.Decode(&snapshot.localTypes) == nil
}

// copy skips a refresh if the file has already been replaced. Retain the
// original digest so load still checks the graph before using any types.
func (g requestGraph) copy(dst *os.File) (requestGraph, error) {
	src, err := os.Open(g.path)
	if err != nil {
		return g, err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil || !os.SameFile(g.file, info) {
		return g, errors.New("wire: cached package graph changed during refresh")
	}
	_, err = io.CopyN(dst, src, g.size)
	return g, err
}

// writeGraph streams the package data so generation needs no second copy.
func writeGraph(f *os.File, meta map[string]*packageMeta, declarations declarationBundle) (requestGraph, error) {
	var g requestGraph
	sum := sha256.New()
	enc := gob.NewEncoder(io.MultiWriter(f, sum))
	if err := enc.Encode(meta); err != nil {
		return g, err
	}
	if err := enc.Encode(declarations); err != nil {
		return g, err
	}
	sum.Sum(g.digest[:0])
	return g, nil
}

// writeIndex uses a separate gob stream so reading a result needs no type
// descriptions from the package graph.
func writeIndex[T any](f *os.File, inputs discoveryInputs, results []T, digest [sha256.Size]byte) error {
	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	for _, record := range []any{inputs, results, digest} {
		if err := enc.Encode(record); err != nil {
			return err
		}
	}
	size := buf.Len()
	sum := sha256.Sum256(buf.Bytes())
	buf.Write(sum[:])
	_, err := f.Write(binary.LittleEndian.AppendUint64(buf.Bytes(), uint64(size)))
	return err
}
