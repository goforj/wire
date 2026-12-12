// Package foo verifies receiver restrictions in method providers.
package foo

// Config distinguishes the receiver from the provider output.
type Config struct{}

// Name provides a printable identifier.
func (Config) Name() string { return "test" }
