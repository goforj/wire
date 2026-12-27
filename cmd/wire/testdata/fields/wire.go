//go:build wireinject

package fields

import "github.com/goforj/wire"

type config struct {
	Port int
}

// port requires the parent configuration before Wire can read Port.
func port() int {
	wire.Build(wire.FieldsOf(new(config), "Port"))
	return 0
}
