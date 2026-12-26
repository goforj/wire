package wire

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGraphErrorMetadata checks that fixture errors retain actionable source details through wrapping.
func TestGraphErrorMetadata(t *testing.T) {
	wireGo, err := os.ReadFile(filepath.Join("..", "..", "wire.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		cycle bool
		want  map[string]string
	}{
		{"Cycle", true, map[string]string{"main.provideBar": "foo.go:31:6", "main.provideFoo": "foo.go:27:6", "main.provideBaz": "foo.go:35:6"}},
		{"FieldsOfCycle", true, map[string]string{"main.provideBar": "foo.go:36:6", "main.provideFoo": "foo.go:32:6", "main.Bar.Bz": "foo.go:29:2"}},
		{"MultipleBindings", false, map[string]string{"main.provideFoo": "foo.go:35:6", "main.provideFooAgain": "foo.go:39:6"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, err := loadTestCase(filepath.Join("testdata", test.name), wireGo)
			if err != nil {
				t.Fatal(err)
			}
			gopath := t.TempDir()
			if err := fixture.materialize(gopath); err != nil {
				t.Fatal(err)
			}
			_, errs := Load(t.Context(), filepath.Join(gopath, "src", "example.com"), append(os.Environ(), "GOPATH="+gopath), "", []string{fixture.pkg})
			if len(errs) == 0 {
				t.Fatal("expected graph errors")
			}
			foundNested := false
			for _, err := range errs {
				var graph *GraphError
				if !errors.As(err, &graph) {
					t.Fatalf("error does not wrap GraphError: %v", err)
				}
				if graph.Cycle != test.cycle || graph.Title == "" || graph.Subject == "" || graph.Hint == "" {
					t.Errorf("incomplete graph metadata: %+v", graph)
				}
				if !test.cycle && (graph.Position == "" || len(graph.Steps) != 2) {
					t.Errorf("incomplete binding conflict: %+v", graph)
				}
				if test.cycle && len(graph.Steps) != 3 {
					t.Errorf("cycle has %d steps, want 3", len(graph.Steps))
				}
				for _, step := range graph.Steps {
					if strings.Join(step.Via, "/") == "SuperSet/Set" {
						foundNested = true
					}
					if step.Name == "" || step.Position == "" {
						t.Errorf("incomplete step: %+v", step)
					}
					if want, ok := test.want[step.Name]; ok {
						if !strings.HasSuffix(filepath.ToSlash(step.Position), "/foo/"+want) {
							t.Errorf("%s position = %q, want suffix %q", step.Name, step.Position, want)
						}
						delete(test.want, step.Name)
					}
				}
			}
			if test.name == "MultipleBindings" && !foundNested {
				t.Error("missing nested provider set path")
			}
			if len(test.want) > 0 {
				t.Errorf("missing graph steps: %v", test.want)
			}
		})
	}
}
