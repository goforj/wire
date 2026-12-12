//go:build wireinject

package foo

import "github.com/goforj/wire"

// inject cannot bind a provider to a local receiver.
func inject(c Config) string {
	wire.Build(c.Name)
	return ""
}
