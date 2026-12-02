package main

import "testing"

// TestInitializeEvent checks the generated injector with a valid and an empty message.
func TestInitializeEvent(t *testing.T) {
	event, err := InitializeEvent("hi there!")
	if err != nil {
		t.Fatal(err)
	}
	if got := event.Greeter.Greet(); got != "hi there!" {
		t.Fatalf("greeting = %q, want hi there!", got)
	}
	if _, err := InitializeEvent(""); err == nil {
		t.Fatal("empty greeting should return a provider error")
	}
}
