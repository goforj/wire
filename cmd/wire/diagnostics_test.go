package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMissingProviderDiagnostics exercises both solver entry points through the actual CLI.
func TestMissingProviderDiagnostics(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "wire.exe")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build wire: %v\n%s", err, out)
	}
	for _, name := range []string{"check", "gen"} {
		t.Run(name, func(t *testing.T) {
			const fixture = "./testdata/diagnostics"
			var stderr bytes.Buffer
			run := func(args ...string) []byte {
				t.Helper()
				stderr.Reset()
				cmd := exec.Command(bin, append([]string{name}, args...)...)
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 {
					t.Fatalf("%v: expected failure, got %v\n%s", args, err, stderr.String())
				}
				return out
			}
			if out := run(fixture); len(out) != 0 {
				t.Fatalf("unexpected stdout: %s", out)
			}
			for _, want := range []string{"no provider found", "additional lines omitted", "required by newController", "hint: Wire has diagnostics.service, but needs *diagnostics.service"} {
				if !strings.Contains(stderr.String(), want) {
					t.Fatalf("missing %q in %s", want, stderr.String())
				}
			}
			var record struct {
				Code, Injector, Position, Hint, Message string
				Missing                                 string `json:"missing_type"`
				Chain                                   []struct {
					Type, Provider, Position string
					Set                      string `json:"provider_set"`
				}
			}
			out := run("-json", fixture)
			if err := json.Unmarshal(out, &record); err != nil {
				t.Fatalf("decode: %v\n%s", err, out)
			}
			if record.Code != "missing-provider" || record.Injector != "initialize" || !strings.Contains(record.Position, "wire.go:") ||
				!strings.HasSuffix(record.Missing, "/diagnostics.service") || !strings.Contains(record.Hint, "pointer") ||
				!strings.Contains(record.Message, "no provider found") || len(record.Chain) != 4 {
				t.Fatalf("unexpected diagnostic: %s", out)
			}
			first := record.Chain[0]
			if first.Provider != "newController" || first.Set != "handlers" || !strings.Contains(first.Position, "wire.go:") ||
				!strings.HasSuffix(first.Type, ".controller") || record.Chain[3].Provider != "newApp" {
				t.Fatalf("wrong dependency path: %s", out)
			}
			if out, err := exec.Command(bin, name, "-json", "../..").Output(); err != nil || len(out) != 0 {
				t.Fatalf("successful run: stdout %q, error %v", out, err)
			}
			out = run("-json", "./testdata/nonexistent")
			var generic map[string]string
			if err := json.Unmarshal(out, &generic); err != nil || generic["code"] != "error" || generic["message"] == "" {
				t.Fatalf("unexpected package diagnostic: %s, %v", out, err)
			}
			out = run("-json", "-cpuprofile", t.TempDir(), fixture)
			if err := json.Unmarshal(out, &generic); err != nil || generic["code"] != "error" || !strings.Contains(generic["message"], "CPU profile") {
				t.Fatalf("unexpected setup diagnostic: %s, %v", out, err)
			}
		})
	}
}
