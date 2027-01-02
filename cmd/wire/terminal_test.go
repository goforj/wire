package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goforj/wire/internal/wire"
	"github.com/rivo/uniseg"
)

// TestDiagnosticView verifies that the terminal keeps the direct consumer and repair visible.
func TestDiagnosticView(t *testing.T) {
	dir := t.TempDir()
	view := diagnosticView{dir: dir, width: 44}
	missing := &wire.MissingProviderError{
		Expected: "*app.Service", Available: "app.Service",
		Injector: "Initialize", Position: filepath.Join(dir, "wire.go") + ":8:1",
		Chain: []wire.Dependency{
			{Display: "app.NewController", ProviderSet: "handlers", Position: filepath.Join(dir, "controller.go") + ":12:6"},
			{Display: "app.NewRouter"},
		},
	}
	got := view.render(fmt.Errorf("wrapped: %w", missing))
	for _, want := range []string{"WIRE   Provider type mismatch", "Expected      *app.Service", "Available     app.Service", "Provider set  handlers", "Initialize  wire.go:8:1", "└─ app.NewRouter\n     └─ app.NewController", "controller.go:12:6", "Suggested fix"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, dir) || strings.Contains(got, "\033") {
		t.Fatal(got)
	}
	for _, line := range strings.Split(got, "\n") {
		if uniseg.StringWidth(line) > view.width {
			t.Fatalf("too wide: %q", line)
		}
	}
	view.color = true
	colored := view.render(missing)
	if !strings.Contains(colored, "\033[2;90m"+strings.Repeat("─", view.width-2)+"\033[0m") {
		t.Fatal("expected a muted divider with its own color reset")
	}
	if !strings.Contains(colored, "\033[1;36mWIRE\033[0m") {
		t.Fatal("missing color reset")
	}
	view.color = false
	missing.Available = ""
	missing.Chain = nil
	missing.Hint = "Register a provider."
	got = view.render(missing)
	if !strings.Contains(got, "Missing provider") || !strings.Contains(got, "Register a provider.") || strings.Contains(got, "Dependency path") {
		t.Fatal(got)
	}
	if view.render(errors.New("ordinary error")) != "" {
		t.Fatal("expected standard logging")
	}
}

// TestGraphDiagnostic distinguishes independent bindings from cyclic dependencies.
func TestGraphDiagnostic(t *testing.T) {
	view := diagnosticView{width: 76}
	graph := &wire.GraphError{Title: "Multiple bindings", Subject: "*app.Store", Position: "wire.go:18:2", Steps: []wire.GraphStep{
		{Name: "app.NewStore", Position: "store.go:9:1"},
		{Name: "app.NewTestStore", Position: "test.go:15:1", Via: []string{"SuperSet", "Set"}},
	}}
	got := view.render(graph)
	want := `  Type          *app.Store        wire.go:18:2
  Binding 1     app.NewStore      store.go:9:1
  Binding 2     app.NewTestStore  test.go:15:1
                via SuperSet → Set`
	if !strings.Contains(got, want) {
		t.Fatal(got)
	}
	view.width = 43
	got = view.render(graph)
	for _, path := range []string{"wire.go:18:2", "store.go:9:1", "test.go:15:1"} {
		if !strings.Contains(got, "\n                "+path+"\n") {
			t.Fatal(got)
		}
	}
	view.width = 29
	graph.Steps[1].Via = nil
	graph.Steps[0].Position = filepath.Join("internal", "store", "store.go") + ":9:1"
	got = view.render(graph)
	if !strings.Contains(got, "Binding 1  app.NewStore\n  "+graph.Steps[0].Position) || !strings.Contains(got, "\n  test.go:15:1") {
		t.Fatal(got)
	}
	view.width = 76
	graph.Cycle = true
	graph.Title = "Dependency cycle"
	got = view.render(graph)
	if strings.Count(got, "app.NewStore") != 2 || !strings.Contains(got, "└─ app.NewTestStore") {
		t.Fatal(got)
	}
}

// TestLinkedDiagnosticPath covers a shell working directory like /tmp on
// macOS when the selected source uses its physical path.
func TestLinkedDiagnosticPath(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "app")
	if err := os.Symlink(root, link); err != nil {
		t.Skip(err)
	}
	view := diagnosticView{dir: link}
	for _, dir := range []string{root, link} {
		if got := view.location(filepath.Join(dir, "wire.go") + ":8:2"); got != "wire.go:8:2" {
			t.Errorf("location for %s = %q", dir, got)
		}
	}
	other := filepath.Join(filepath.Dir(root), "other.go") + ":1:1"
	if got := view.location(other); got != other {
		t.Errorf("external path changed to %q", got)
	}
}

// TestMissingFieldParent keeps the field declaration visible when no constructor consumes the missing type.
func TestMissingFieldParent(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	_, errs := wire.Load(t.Context(), dir, os.Environ(), "", []string{"./testdata/fields"})
	if len(errs) != 1 {
		t.Fatalf("expected one missing parent, got %v", errs)
	}
	view := diagnosticView{width: 80, dir: dir}
	got := view.render(errs[0])
	if !strings.Contains(got, "wire.FieldsOf · fields.config.Port") || !strings.Contains(got, "wire.go:8:") {
		t.Fatal(got)
	}
	view.width = 26
	view.dir = filepath.Join(dir, "testdata", "fields")
	got = view.render(errs[0])
	if !strings.Contains(got, "└─ wire.FieldsOf\n     fields.config.Port\n     wire.go:8:") {
		t.Fatal(got)
	}
}

// TestBindingDisplayWidth covers wide glyphs and combining marks in the same column.
func TestBindingDisplayWidth(t *testing.T) {
	view := diagnosticView{width: 42}
	graph := &wire.GraphError{Title: "Multiple bindings", Subject: "cafe\u0301", Position: "路径.go:9:1", Steps: []wire.GraphStep{
		{Name: "database.Open", Position: "a.go:1:1"},
		{Name: "database.打开", Position: "b.go:1:1"},
	}}
	got := view.render(graph)
	want := "  Type          cafe\u0301           路径.go:9:1\n  Binding 1     database.Open  a.go:1:1\n  Binding 2     database.打开  b.go:1:1"
	if !strings.Contains(got, want) {
		t.Fatal(got)
	}
	view.width--
	got = view.render(graph)
	for _, path := range []string{"路径.go:9:1", "a.go:1:1", "b.go:1:1"} {
		if !strings.Contains(got, "\n                "+path+"\n") {
			t.Fatal(got)
		}
	}
}

// TestNarrowDiagnostics keeps identifiers intact when labels would force a wrap.
func TestNarrowDiagnostics(t *testing.T) {
	view := diagnosticView{width: 28}
	missing := &wire.MissingProviderError{
		Expected: "*diagnostics.service", Available: "diagnostics.service",
		Injector: "Initialize", Chain: []wire.Dependency{{Display: "diagnostics.newController"}},
	}
	got := view.render(missing)
	for _, want := range []string{"  WIRE\n  Provider type mismatch", "  Expected\n  *diagnostics.service\n  Available\n  diagnostics.service", "\n  └diagnostics.newController\n"} {
		if !strings.Contains(got, want) {
			t.Fatal(got)
		}
	}
	graph := &wire.GraphError{Title: "Multiple bindings", Subject: "*app.Store", Steps: []wire.GraphStep{
		{Name: "database.NewTestPool", Position: "pool.go:3:1"},
	}}
	bindings := view.render(graph)
	if !strings.Contains(bindings, "  Type\n  *app.Store\n  Binding 1\n  database.NewTestPool\n  pool.go:3:1") {
		t.Fatal(bindings)
	}
	for _, line := range strings.Split(got+bindings, "\n") {
		if uniseg.StringWidth(line) > view.width {
			t.Fatalf("too wide: %q", line)
		}
	}
	view.color = true
	if colored := view.render(missing); !strings.Contains(colored, "Expected\033[0m\n  \033[1;33m*diagnostics.service\033[0m") {
		t.Fatal(colored)
	}
}

// TestCompactBranches checks the last few columns before a connector would split the name.
func TestCompactBranches(t *testing.T) {
	for room, prefix := range []string{"", "└", "└ ", "└─ "} {
		view := diagnosticView{width: 27 + room}
		var b strings.Builder
		view.path(&b, []wire.GraphStep{{Name: "Initialize"}, {Name: "diagnostics.newController"}})
		if !strings.HasSuffix(b.String(), "\n  "+prefix+"diagnostics.newController\n") {
			t.Fatal(b.String())
		}
	}
}

// TestUnsafePointerSubstitutions checks that the solver passes the direct consumer to hint selection.
func TestUnsafePointerSubstitutions(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	_, errs := wire.Load(t.Context(), dir, os.Environ(), "", []string{"./testdata/mismatch"})
	want := map[string]bool{"port": true, "portPointer": true}
	view := diagnosticView{dir: dir, width: 80}
	for _, err := range errs {
		var missing *wire.MissingProviderError
		if !errors.As(err, &missing) || !want[missing.Injector] {
			t.Fatalf("unexpected diagnostic: %v", err)
		}
		delete(want, missing.Injector)
		if got := view.render(err); missing.Hint != "Provide *mismatch.config." || !strings.Contains(got, "\n  Provide *mismatch.config.\n") {
			t.Errorf("%s: unsafe repair in %s", missing.Injector, got)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing diagnostics: %v", want)
	}
}
