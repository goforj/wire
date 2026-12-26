//go:build wireinject

package mismatch

import "github.com/goforj/wire"

type config struct {
	Port int
}

// choosePort already consumes the available value, so replacing the pointer would duplicate it.
func choosePort(base config, override *config) int { return override.Port }

// port exercises a duplicate input inside a provider set.
func port(base config) int {
	wire.Build(choosePort)
	return 0
}

// portPointer needs a pointer parent for FieldsOf to provide *int.
func portPointer(base config) *int {
	wire.Build(wire.FieldsOf(new(*config), "Port"))
	return nil
}
