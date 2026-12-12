//go:build wireinject && go1.18

package main

import (
	"example.com/config"
	"github.com/goforj/wire"
)

// initResult requires both providers without injecting their receivers.
func initResult() (bool, error) {
	wire.Build(initial.Next, config.Enabled.Build)
	return false, nil
}
