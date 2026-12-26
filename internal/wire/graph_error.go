package wire

import (
	"go/token"
	"go/types"
)

// GraphError carries display details alongside the original solver message.
type GraphError struct {
	message                        string
	Cycle                          bool
	Title, Subject, Position, Hint string
	Steps                          []GraphStep
}

// GraphStep identifies one declaration along a cycle or one conflicting binding.
type GraphStep struct {
	Name, Position string
	// Field is the selector read by a wire.FieldsOf step.
	Field string
	Via   []string
}

// Error preserves the solver text used by existing tools.
func (e *GraphError) Error() string { return e.message }

// bindingStep follows named sets to the declaration that actually supplies the type.
func bindingStep(fset *token.FileSet, typ types.Type, src *providerSetSrc) GraphStep {
	var via []string
	for src.Import != nil {
		set := src.Import.VarName
		if set == "" {
			set = fset.Position(src.Import.Pos).String()
		}
		via = append(via, set)
		src = src.Import.srcMap.At(typ).(*providerSetSrc)
	}
	var name string
	var pos token.Pos
	switch {
	case src.Provider != nil:
		name, pos = src.Provider.Pkg.Name()+"."+src.Provider.Name, src.Provider.Pos
	case src.InjectorArg != nil:
		arg := src.InjectorArg
		name, pos = arg.Args.Name+" argument "+arg.Args.Tuple.At(arg.Index).Name(), arg.Args.Pos
	case src.Binding != nil:
		name, pos = "wire.Bind", src.Binding.Pos
	case src.Field != nil:
		name, pos = src.Field.Name, src.Field.Pos
	case src.Value != nil:
		name, pos = "wire.Value", src.Value.Pos
	}
	return GraphStep{Name: name, Via: via, Position: fset.Position(pos).String()}
}
