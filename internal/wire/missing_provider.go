package wire

import (
	"fmt"
	"go/types"
	"strings"
)

// MissingProviderError retains the dependency path for callers that need more than the original error text.
type MissingProviderError struct {
	Injector    string       `json:"injector"`
	Position    string       `json:"position"`
	MissingType string       `json:"missing_type"`
	Chain       []Dependency `json:"chain,omitempty"`
	Hint        string       `json:"hint"`
}

// Dependency identifies a consumer and its provider, even when imported through a set.
type Dependency struct {
	Type        string `json:"type"`
	ProviderSet string `json:"provider_set,omitempty"`
	Source      string `json:"source"`
	Provider    string `json:"provider,omitempty"`
	Position    string `json:"position,omitempty"`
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

// providerHint only recommends a specific binding when the graph has one concrete candidate.
func providerHint(set *ProviderSet, missing types.Type) string {
	short := func(t types.Type) string {
		return types.TypeString(t, func(pkg *types.Package) string { return pkg.Name() })
	}
	if iface, ok := missing.Underlying().(*types.Interface); ok {
		if iface.NumMethods() > 0 {
			var candidate types.Type
			for _, t := range set.Outputs() {
				if types.IsInterface(t) || !types.Implements(t, iface) {
					continue
				}
				if candidate != nil {
					return fmt.Sprintf("Multiple types implement %s. Choose one with wire.Bind.", short(missing))
				}
				candidate = t
			}
			if candidate != nil {
				return fmt.Sprintf("%s implements %s. Use wire.Bind if this is the intended implementation.", short(candidate), short(missing))
			}
		}
		return fmt.Sprintf("Provide %s directly or bind an implementation with wire.Bind.", short(missing))
	}
	var other types.Type = types.NewPointer(missing)
	if ptr, ok := types.Unalias(missing).(*types.Pointer); ok {
		other = ptr.Elem()
	}
	if !set.For(other).IsNil() {
		return fmt.Sprintf("Wire has %s, but needs %s. Check the pointer type on the provider and consumer.", short(other), short(missing))
	}
	return fmt.Sprintf("Add a provider returning %s to wire.Build or one of its provider sets.", short(missing))
}
