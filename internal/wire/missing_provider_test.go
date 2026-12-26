package wire

import (
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/types/typeutil"
)

// TestProviderHint checks that suggestions depend on the actual types available to the injector.
func TestProviderHint(t *testing.T) {
	errType := types.Universe.Lookup("error").Type()
	text := types.Typ[types.String]
	result := types.NewTuple(types.NewVar(0, nil, "", text))
	failure := types.NewNamed(types.NewTypeName(0, nil, "Failure", nil), text, nil)
	sig := types.NewSignatureType(types.NewVar(0, nil, "", failure), nil, nil, nil, result, false)
	failure.AddMethod(types.NewFunc(0, nil, "Error", sig))
	for _, test := range []struct {
		name      string
		missing   types.Type
		available []types.Type
		want      string
	}{
		{"missing output", text, nil, "Add a provider returning string"},
		{"pointer needed", types.NewPointer(text), []types.Type{text}, "Wire has string, but needs *string"},
		{"value needed", text, []types.Type{types.NewPointer(text)}, "Wire has *string, but needs string"},
		{"no candidate", errType, []types.Type{text, types.NewInterfaceType(nil, nil).Complete()}, "Provide error directly"},
		{"single candidate", errType, []types.Type{failure}, "Failure implements error"},
		{"ambiguous", errType, []types.Type{failure, types.NewPointer(failure)}, "Multiple types implement error"},
		{"empty interface", types.NewInterfaceType(nil, nil).Complete(), []types.Type{text}, "Provide interface{} directly"},
	} {
		t.Run(test.name, func(t *testing.T) {
			set := &ProviderSet{providerMap: new(typeutil.Map)}
			for _, typ := range test.available {
				set.providerMap.Set(typ, &ProvidedType{t: typ, p: &Provider{}})
			}
			if got, _ := providerHint(set, test.missing); !strings.Contains(got, test.want) {
				t.Fatalf("hint = %q, want %q", got, test.want)
			}
		})
	}
}
