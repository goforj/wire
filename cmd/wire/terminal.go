package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/goforj/wire/internal/wire"
	"github.com/rivo/uniseg"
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
	return diagnosticView{width: min(88, max(2, width-2)), color: shouldColorStderr(), dir: dir}
}

// style confines color to labels, leaving paths readable on light and dark backgrounds.
func (v diagnosticView) style(code, s string) string {
	if !v.color || s == "" {
		return s
	}
	return "\033[" + code + "m" + s + ansiReset
}

// location preserves the line and column suffix used by editor terminals.
func (v diagnosticView) location(pos string) string {
	last := strings.LastIndexByte(pos, ':')
	if last <= 0 {
		return pos
	}
	i := strings.LastIndexByte(pos[:last], ':')
	if i <= 0 {
		return pos
	}
	rel, err := filepath.Rel(v.dir, pos[:i])
	if err == nil && filepath.IsLocal(rel) {
		return rel + pos[i:]
	}
	// Go can resolve a symlink in the working directory before reporting a file.
	if dir, err := filepath.EvalSymlinks(v.dir); err == nil && dir != v.dir {
		if rel, err := filepath.Rel(dir, pos[:i]); err == nil && filepath.IsLocal(rel) {
			return rel + pos[i:]
		}
	}
	return pos
}

// row prints an unstyled value alongside its label or tree branch.
func (v diagnosticView) row(b *strings.Builder, prefix, name, pos string) {
	v.valueRow(b, prefix, name, pos, "")
}

// valueRow measures terminal cells before adding color. Move the value or
// location to the next line when the remaining space would split an identifier.
func (v diagnosticView) valueRow(b *strings.Builder, prefix, name, pos, color string) {
	indent := uniseg.StringWidth(prefix)
	width := uniseg.StringWidth(name)
	if 2+indent+width > v.width && prefix != "" {
		if label := strings.TrimSpace(prefix); label != "" {
			fmt.Fprintln(b, "  "+v.style("2", label))
		}
		prefix = ""
		indent = 0
	}
	if color != "" {
		name = v.style(color, name)
	}
	fmt.Fprint(b, "  ", v.style("2", prefix), name)
	if path := v.location(pos); path != "" {
		sep := "  "
		pathWidth := uniseg.StringWidth(path)
		if indent+width+pathWidth+4 > v.width {
			sep = "\n  " + strings.Repeat(" ", min(indent, max(0, v.width-2-pathWidth)))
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
		n := uniseg.StringWidth(word)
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
		if step.Field != "" && 2+uniseg.StringWidth(step.Name+" · "+step.Field) <= v.width {
			step.Name += " · " + step.Field
			step.Field = ""
		}
		if i > 0 {
			room := v.width - 2 - uniseg.StringWidth(step.Name)
			switch {
			case room >= 3:
				depth := min(i-1, (room-3)/3)
				prefix = strings.Repeat("   ", depth) + "└─ "
			case room == 2:
				prefix = "└ "
			case room == 1:
				prefix = "└"
			}
		}
		if step.Field != "" {
			v.row(b, prefix, step.Name, "")
			prefix = strings.Repeat(" ", min(uniseg.StringWidth(prefix), max(0, v.width-2-uniseg.StringWidth(step.Field))))
			step.Name = step.Field
		}
		v.row(b, prefix, step.Name, step.Position)
	}
}

// bindings aligns the type and both declarations as a group. If any location
// cannot fit, all locations move below their declarations.
func (v diagnosticView) bindings(b *strings.Builder, graph *wire.GraphError) {
	nameWidth := uniseg.StringWidth(graph.Subject)
	pathWidth := uniseg.StringWidth(v.location(graph.Position))
	for _, step := range graph.Steps {
		nameWidth = max(nameWidth, uniseg.StringWidth(step.Name))
		pathWidth = max(pathWidth, uniseg.StringWidth(v.location(step.Position)))
	}
	// Preserve the normal label column when possible, with two spaces after "Binding 1".
	indent := max(11, min(14, v.width-2-nameWidth))
	stack := 2+indent+nameWidth > v.width
	if stack {
		indent = 0
	}
	pathIndent := min(indent, max(0, v.width-2-pathWidth))
	inline := !stack && 2+indent+nameWidth+2+pathWidth <= v.width
	write := func(label, name, pos string) {
		prefix := fmt.Sprintf("%-*s", indent, label)
		if stack {
			fmt.Fprintln(b, "  "+v.style("2", label))
			prefix = ""
		}
		if inline && pos != "" {
			name += strings.Repeat(" ", nameWidth-uniseg.StringWidth(name))
		}
		if inline || pos == "" {
			v.row(b, prefix, name, pos)
			return
		}
		v.row(b, prefix, name, "")
		path := v.location(pos)
		v.valueRow(b, strings.Repeat(" ", pathIndent), path, "", "36")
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
		sep := "   "
		if 9+uniseg.StringWidth(title) > v.width {
			sep = "\n  "
		}
		fmt.Fprintln(&b, "\n  "+v.style("1;36", "WIRE")+sep+v.style("1", title))
		fmt.Fprintln(&b, "  "+v.style("2;90", strings.Repeat("─", v.width-2)))
	}
	switch {
	case errors.As(err, &missing):
		hint := missing.Hint
		if missing.Available != "" {
			heading("Provider type mismatch")
			v.valueRow(&b, "Expected      ", missing.Expected, "", "1;33")
			v.row(&b, "Available     ", missing.Available, "")
			hint = fmt.Sprintf("Provide %s or request %s instead.", missing.Expected, missing.Available)
		} else {
			heading("Missing provider")
			v.valueRow(&b, "Required      ", missing.Expected, "", "1;33")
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
				steps = append(steps, wire.GraphStep{Name: missing.Chain[i].Display, Field: missing.Chain[i].Field})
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
