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

package wire

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestGenerateNoInjectorWithHeaderProducesNoOutput(t *testing.T) {
	root := t.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/noinject\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "pkg.go"), []byte("package pkg\n\nfunc Value() string { return \"v\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(),
		"WIRE_CACHE_DIR="+t.TempDir(),
		"WIRE_OUTPUT_CACHE=1",
		"WIRE_LOADER_ARTIFACTS=1",
	)
	header := []byte("// Copyright 2026 Example Corp.\n// Licensed under the Apache License, Version 2.0.\n")

	for attempt := 1; attempt <= 2; attempt++ {
		gens, errs := Generate(context.Background(), pkgDir, env, []string{"."}, &GenerateOptions{Header: header})
		if len(errs) != 0 {
			t.Fatalf("attempt %d: Generate errors = %v", attempt, errs)
		}
		if len(gens) != 1 {
			t.Fatalf("attempt %d: generated %d results, want 1", attempt, len(gens))
		}
		if len(gens[0].Errs) != 0 {
			t.Fatalf("attempt %d: package errors = %v", attempt, gens[0].Errs)
		}
		if len(gens[0].Content) != 0 {
			t.Fatalf("attempt %d: generated content = %q, want none", attempt, gens[0].Content)
		}
		if _, err := os.Stat(gens[0].OutputPath); !os.IsNotExist(err) {
			t.Fatalf("attempt %d: output file %q was written (stat err = %v)", attempt, gens[0].OutputPath, err)
		}
	}
}
