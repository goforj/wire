package wire

import (
	"fmt"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/types/typeutil"
)

// MissingProviderError retains the dependency path for callers that need more than the original error text.
type MissingProviderError struct {
	// sourcePackages records the providers whose exported positions lack columns.
	sourcePackages []string
	// Expected and Available use package names for terminal output only.
	Expected    string       `json:"-"`
	Available   string       `json:"-"`
	Injector    string       `json:"injector"`
	Position    string       `json:"position"`
	MissingType string       `json:"missing_type"`
	Chain       []Dependency `json:"chain,omitempty"`
	Hint        string       `json:"hint"`
}

// Dependency identifies a consumer and its provider, even when imported through a set.
type Dependency struct {
	// Display names the constructor or binding without the full import path.
	Display string `json:"-"`
	Type    string `json:"type"`
	// Field keeps the selector intact when the terminal stacks it below wire.FieldsOf.
	Field       string `json:"-"`
	ProviderSet string `json:"provider_set,omitempty"`
	Source      string `json:"source"`
	Provider    string `json:"provider,omitempty"`
	Position    string `json:"position,omitempty"`
}

// providerPosition keeps the source request separate from the public diagnostic.
func (e *MissingProviderError) providerPosition(pkg *types.Package, pos token.Position) string {
	if pos.Column <= 1 {
		var path string
		if pkg != nil {
			path = pkg.Path()
		}
		e.sourcePackages = append(e.sourcePackages, path)
	}
	return pos.String()
}

// Error preserves the original solver text for existing consumers.
func (e *MissingProviderError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "no provider found for %s", e.MissingType)
	if len(e.Chain) == 0 {
		b.WriteString(", output of injector")
	}
	for _, step := range e.Chain {
		fmt.Fprintf(&b, "\nneeded by %s in %s", step.Type, step.Source)
	}
	return b.String()
}

// shortType keeps full import paths in the machine-readable diagnostic.
func shortType(t types.Type) string {
	return types.TypeString(t, func(pkg *types.Package) string { return pkg.Name() })
}

// providerHint returns the available pointer counterpart separately so the terminal never parses prose.
func providerHint(set *ProviderSet, missing types.Type, consumer ProvidedType) (hint, available string) {
	if iface, ok := missing.Underlying().(*types.Interface); ok {
		if iface.NumMethods() > 0 {
			var candidate types.Type
			for _, t := range set.Outputs() {
				if types.IsInterface(t) || !types.Implements(t, iface) || providerRequires(set, t, missing) {
					continue
				}
				if candidate != nil {
					return fmt.Sprintf("Multiple types implement %s. Choose one with wire.Bind.", shortType(missing)), ""
				}
				candidate = t
			}
			if candidate != nil {
				return fmt.Sprintf("%s implements %s. Use wire.Bind if this is the intended implementation.", shortType(candidate), shortType(missing)), ""
			}
		}
		return fmt.Sprintf("Provide %s directly.", shortType(missing)), ""
	}
	var other types.Type = types.NewPointer(missing)
	if ptr, ok := types.Unalias(missing).(*types.Pointer); ok {
		other = ptr.Elem()
	}
	if !set.For(other).IsNil() && !providerRequires(set, other, missing) {
		// Changing a FieldsOf parent can add or remove pointer outputs.
		if consumer.IsField() {
			return fmt.Sprintf("Provide %s.", shortType(missing)), ""
		}
		// Wire rejects duplicate parameter and struct field types.
		if consumer.IsProvider() {
			for _, arg := range consumer.Provider().Args {
				if types.Identical(arg.Type, other) {
					return fmt.Sprintf("Provide %s.", shortType(missing)), ""
				}
			}
		}
		return fmt.Sprintf("Wire has %s, but needs %s. Check the pointer type on the provider and consumer.", shortType(other), shortType(missing)), shortType(other)
	}
	return fmt.Sprintf("Add a provider returning %s to wire.Build or one of its provider sets.", shortType(missing)), ""
}

// providerRequires rejects suggestions that would introduce a dependency cycle if selected.
func providerRequires(set *ProviderSet, candidate, missing types.Type) bool {
	var visited typeutil.Map
	pending := []types.Type{candidate}
	for len(pending) > 0 {
		typ := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if types.Identical(typ, missing) {
			return true
		}
		if visited.At(typ) != nil {
			continue
		}
		visited.Set(typ, true)
		provided := set.For(typ)
		if provided.IsNil() {
			continue
		}
		if !types.Identical(typ, provided.Type()) {
			pending = append(pending, provided.Type())
			continue
		}
		switch {
		case provided.IsProvider():
			for _, arg := range provided.Provider().Args {
				pending = append(pending, arg.Type)
			}
		case provided.IsField():
			pending = append(pending, provided.Field().Parent)
		}
	}
	return false
}
