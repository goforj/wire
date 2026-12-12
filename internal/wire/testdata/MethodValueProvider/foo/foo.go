//go:build go1.18

// Package main exercises local and imported receivers.
package main

import "fmt"

// counter tests automatic pointer addressing.
type counter int

// Next produces a value from a package variable.
func (c *counter) Next() int { *c++; return int(*c) }

// initial provides the state for the local method.
var initial counter = 41

// main exercises both bound methods in one injector.
func main() {
	r, err := initResult()
	if err != nil {
		panic(err)
	}
	fmt.Println(initial, r)
}
