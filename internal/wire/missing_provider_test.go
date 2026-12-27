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
			if got, _ := providerHint(set, test.missing, ProvidedType{}); !strings.Contains(got, test.want) {
				t.Fatalf("hint = %q, want %q", got, test.want)
			}
		})
	}
}

// TestProviderHintDependencies prevents suggestions that depend on the missing type themselves.
func TestProviderHintDependencies(t *testing.T) {
	errType := types.Universe.Lookup("error").Type()
	text := types.Typ[types.String]
	failure := types.NewNamed(types.NewTypeName(0, nil, "Failure", nil), text, nil)
	result := types.NewTuple(types.NewVar(0, nil, "", text))
	sig := types.NewSignatureType(types.NewVar(0, nil, "", failure), nil, nil, nil, result, false)
	failure.AddMethod(types.NewFunc(0, nil, "Error", sig))
	ptr := types.NewPointer(failure)
	bridge := types.NewInterfaceType(nil, nil).Complete()
	parent := types.NewStruct([]*types.Var{types.NewVar(0, nil, "Failure", failure)}, nil)
	for _, test := range []struct {
		name      string
		missing   types.Type
		graph     map[types.Type]*ProvidedType
		want      string
		available string
	}{
		{
			name: "direct interface dependency", missing: errType,
			graph: map[types.Type]*ProvidedType{failure: hintProviderType(failure, errType)},
			want:  "Provide error directly.",
		},
		{
			name: "transitive interface dependency", missing: errType,
			graph: map[types.Type]*ProvidedType{failure: hintProviderType(failure, text), text: hintProviderType(text, errType)},
			want:  "Provide error directly.",
		},
		{
			name: "dependency through binding", missing: errType,
			graph: map[types.Type]*ProvidedType{
				failure: hintProviderType(failure, bridge), bridge: hintProviderType(text, errType), text: hintProviderType(text, errType),
			},
			want: "Provide error directly.",
		},
		{
			name: "dependency through field", missing: errType,
			graph: map[types.Type]*ProvidedType{
				failure: {t: failure, f: &Field{Parent: parent}}, parent: hintProviderType(parent, errType),
			},
			want: "Provide error directly.",
		},
		{
			name: "safe implementation remains", missing: errType,
			graph: map[types.Type]*ProvidedType{failure: hintProviderType(failure, errType), ptr: hintProviderType(ptr)},
			want:  "*Failure implements error.",
		},
		{
			name: "pointer requires value", missing: failure,
			graph: map[types.Type]*ProvidedType{ptr: hintProviderType(ptr, failure)},
			want:  "Add a provider returning Failure",
		},
		{
			name: "value requires pointer transitively", missing: ptr,
			graph: map[types.Type]*ProvidedType{failure: hintProviderType(failure, text), text: hintProviderType(text, ptr)},
			want:  "Add a provider returning *Failure",
		},
		{
			name: "safe field", missing: errType,
			graph: map[types.Type]*ProvidedType{
				failure: {t: failure, f: &Field{Parent: parent}}, parent: {t: parent, v: &Value{Out: parent}},
			},
			want: "Failure implements error.",
		},
		{
			name: "safe argument", missing: ptr,
			graph: map[types.Type]*ProvidedType{failure: {t: failure, a: &InjectorArg{}}},
			want:  "Wire has Failure, but needs *Failure", available: "Failure",
		},
		{
			name: "unprovided unrelated dependency", missing: errType,
			graph: map[types.Type]*ProvidedType{failure: hintProviderType(failure, text)},
			want:  "Failure implements error.",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			set := &ProviderSet{providerMap: new(typeutil.Map)}
			for typ, provided := range test.graph {
				set.providerMap.Set(typ, provided)
			}
			hint, available := providerHint(set, test.missing, ProvidedType{})
			if !strings.Contains(hint, test.want) || available != test.available {
				t.Fatalf("providerHint = (%q, %q), want (%q, %q)", hint, available, test.want, test.available)
			}
			if strings.HasPrefix(test.want, "Provide ") && strings.Contains(hint, "wire.Bind") {
				t.Fatalf("hint recommends binding an unsafe implementation: %q", hint)
			}
		})
	}
}

// hintProviderType builds a provider graph node with the dependencies relevant to hint selection.
func hintProviderType(typ types.Type, dependencies ...types.Type) *ProvidedType {
	provider := &Provider{}
	for _, dependency := range dependencies {
		provider.Args = append(provider.Args, ProviderInput{Type: dependency})
	}
	return &ProvidedType{t: typ, p: provider}
}

// TestProviderHintDuplicateInput covers both directions of a pointer mismatch.
func TestProviderHintDuplicateInput(t *testing.T) {
	value := types.Typ[types.String]
	ptr := types.NewPointer(value)
	consumer := hintProviderType(types.Typ[types.Int], value, ptr)
	for _, missing := range []types.Type{value, ptr} {
		set := &ProviderSet{providerMap: new(typeutil.Map)}
		for _, arg := range consumer.Provider().Args {
			if !types.Identical(arg.Type, missing) {
				set.providerMap.Set(arg.Type, hintProviderType(arg.Type))
			}
		}
		hint, available := providerHint(set, missing, *consumer)
		if hint != "Provide "+shortType(missing)+"." || available != "" {
			t.Fatalf("unsafe substitution for %s: %q (%q)", missing, hint, available)
		}
	}
}
