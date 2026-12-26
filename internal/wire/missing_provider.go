package wire

import (
	"fmt"
	"go/types"
	"strings"
)

// MissingProviderError retains the dependency path for callers that need more than the original error text.
type MissingProviderError struct {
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
	Display     string `json:"-"`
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

// shortType keeps full import paths in the machine-readable diagnostic.
func shortType(t types.Type) string {
	return types.TypeString(t, func(pkg *types.Package) string { return pkg.Name() })
}

// providerHint returns the available pointer counterpart separately so the terminal never parses prose.
func providerHint(set *ProviderSet, missing types.Type) (hint, available string) {
	if iface, ok := missing.Underlying().(*types.Interface); ok {
		if iface.NumMethods() > 0 {
			var candidate types.Type
			for _, t := range set.Outputs() {
				if types.IsInterface(t) || !types.Implements(t, iface) {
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
		return fmt.Sprintf("Provide %s directly or bind an implementation with wire.Bind.", shortType(missing)), ""
	}
	var other types.Type = types.NewPointer(missing)
	if ptr, ok := types.Unalias(missing).(*types.Pointer); ok {
		other = ptr.Elem()
	}
	if !set.For(other).IsNil() {
		return fmt.Sprintf("Wire has %s, but needs %s. Check the pointer type on the provider and consumer.", shortType(other), shortType(missing)), shortType(other)
	}
	return fmt.Sprintf("Add a provider returning %s to wire.Build or one of its provider sets.", shortType(missing)), ""
}
