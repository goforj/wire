//go:build go1.18

// Package config holds the receiver in a different package from the injector.
package config

// Factory captures a typed default.
type Factory[T any] struct{ value T }

// Build verifies type substitution, argument injection and error handling.
func (f Factory[T]) Build(delta int) (T, error) {
	return f.value, nil
}

// Enabled is the selected configuration.
var Enabled = Factory[bool]{true}
