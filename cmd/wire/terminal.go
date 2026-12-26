package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/goforj/wire/internal/wire"
)

// diagnosticView keeps layout independent of whether color is enabled.
type diagnosticView struct {
	width int
	color bool
	dir   string
}

// newDiagnosticView limits reading width on wide terminals.
func newDiagnosticView() diagnosticView {
	width := stderrColumns()
	if width <= 0 {
		width, _ = strconv.Atoi(os.Getenv("COLUMNS"))
	}
	if width <= 0 {
		width = 80
	}
	dir, _ := os.Getwd()
	return diagnosticView{width: min(88, max(28, width-2)), color: shouldColorStderr(), dir: dir}
}

// style confines color to labels, leaving paths readable on light and dark backgrounds.
func (v diagnosticView) style(code, s string) string {
	if !v.color {
		return s
	}
	return "\033[" + code + "m" + s + ansiReset
}

// location preserves the line and column suffix used by editor terminals.
func (v diagnosticView) location(pos string) string {
	if pos == "" {
		return ""
	}
	last := strings.LastIndexByte(pos, ':')
	if last > 0 {
		if i := strings.LastIndexByte(pos[:last], ':'); i > 0 {
			if rel, err := filepath.Rel(v.dir, pos[:i]); err == nil && filepath.IsLocal(rel) {
				return rel + pos[i:]
			}
		}
	}
	return pos
}

// row moves a source location below its declaration when the two cannot fit together.
func (v diagnosticView) row(b *strings.Builder, prefix, name, pos string) {
	fmt.Fprint(b, "  ", v.style("2", prefix), name)
	if path := v.location(pos); path != "" {
		sep := "  "
		if utf8.RuneCountInString(prefix+name+path)+4 > v.width {
			sep = "\n  " + strings.Repeat(" ", min(utf8.RuneCountInString(prefix), max(0, v.width-2-utf8.RuneCountInString(path))))
		}
		fmt.Fprint(b, sep, v.style("36", path))
	}
	b.WriteByte('\n')
}

// suggestion wraps between words so identifiers remain copyable.
func (v diagnosticView) suggestion(b *strings.Builder, hint string) {
	fmt.Fprintln(b, "\n  "+v.style("1;32", "Suggested fix"))
	col := 0
	for _, word := range strings.Fields(hint) {
		n := utf8.RuneCountInString(word)
		if col > 0 && col+1+n > v.width {
			b.WriteByte('\n')
			col = 0
		}
		if col == 0 {
			b.WriteString("  ")
			col = 2
		} else {
			b.WriteByte(' ')
			col++
		}
		b.WriteString(word)
		col += n
	}
	b.WriteString("\n\n")
}

// path shows the root first and limits indentation for deep graphs on narrow terminals.
func (v diagnosticView) path(b *strings.Builder, steps []wire.GraphStep) {
	fmt.Fprintln(b, "\n  "+v.style("1", "Dependency path"))
	for i, step := range steps {
		prefix := ""
		if i > 0 {
			depth := min(i-1, max(0, (v.width-5-utf8.RuneCountInString(step.Name))/3))
			prefix = strings.Repeat("   ", depth) + "└─ "
		}
		v.row(b, prefix, step.Name, step.Position)
	}
}

// bindings aligns the type and both declarations as a group. If any location
// cannot fit, all locations move below their declarations.
func (v diagnosticView) bindings(b *strings.Builder, graph *wire.GraphError) {
	nameWidth := utf8.RuneCountInString(graph.Subject)
	pathWidth := utf8.RuneCountInString(v.location(graph.Position))
	for _, step := range graph.Steps {
		nameWidth = max(nameWidth, utf8.RuneCountInString(step.Name))
		pathWidth = max(pathWidth, utf8.RuneCountInString(v.location(step.Position)))
	}
	// Preserve the normal label column when possible, with two spaces after "Binding 1".
	indent := max(11, min(14, v.width-2-nameWidth))
	pathIndent := min(indent, max(0, v.width-2-pathWidth))
	inline := 2+indent+nameWidth+2+pathWidth <= v.width
	write := func(label, name, pos string) {
		prefix := fmt.Sprintf("%-*s", indent, label)
		if inline && pos != "" {
			name = fmt.Sprintf("%-*s", nameWidth, name)
		}
		if inline || pos == "" {
			v.row(b, prefix, name, pos)
			return
		}
		v.row(b, prefix, name, "")
		path := v.location(pos)
		v.row(b, strings.Repeat(" ", pathIndent), v.style("36", path), "")
	}
	write("Type", graph.Subject, graph.Position)
	for i, step := range graph.Steps {
		write(fmt.Sprintf("Binding %d", i+1), step.Name, step.Position)
		if len(step.Via) > 0 {
			v.row(b, strings.Repeat(" ", indent)+"via ", strings.Join(step.Via, " → "), "")
		}
	}
}

// render uses typed solver data rather than interpreting error strings.
func (v diagnosticView) render(err error) string {
	var missing *wire.MissingProviderError
	var graph *wire.GraphError
	var b strings.Builder
	heading := func(title string) {
		fmt.Fprintln(&b, "\n  "+v.style("1;36", "WIRE")+"   "+v.style("1", title))
		fmt.Fprintln(&b, "  "+v.style("2;90", strings.Repeat("─", v.width-2)))
	}
	switch {
	case errors.As(err, &missing):
		hint := missing.Hint
		if missing.Available != "" {
			heading("Provider type mismatch")
			v.row(&b, "Expected      ", v.style("1;33", missing.Expected), "")
			v.row(&b, "Available     ", missing.Available, "")
			hint = fmt.Sprintf("Provide %s or request %s instead.", missing.Expected, missing.Available)
		} else {
			heading("Missing provider")
			v.row(&b, "Required      ", v.style("1;33", missing.Expected), "")
		}
		if len(missing.Chain) == 0 {
			v.row(&b, "Injector      ", missing.Injector, missing.Position)
		} else {
			first := missing.Chain[0]
			if first.ProviderSet != "" {
				v.row(&b, "Provider set  ", first.ProviderSet, "")
			}
			steps := []wire.GraphStep{{Name: missing.Injector, Position: missing.Position}}
			for i := len(missing.Chain) - 1; i >= 0; i-- {
				steps = append(steps, wire.GraphStep{Name: missing.Chain[i].Display})
			}
			steps[len(steps)-1].Position = first.Position
			v.path(&b, steps)
		}
		v.suggestion(&b, hint)
	case errors.As(err, &graph):
		heading(graph.Title)
		if graph.Cycle {
			v.row(&b, "Type          ", graph.Subject, graph.Position)
			steps := append([]wire.GraphStep(nil), graph.Steps...)
			v.path(&b, append(steps, wire.GraphStep{Name: steps[0].Name}))
		} else {
			v.bindings(&b, graph)
		}
		v.suggestion(&b, graph.Hint)
	default:
		return ""
	}
	return b.String()
}
