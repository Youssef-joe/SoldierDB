package main

import (
	"errors"
	"strings"
	"testing"
)

func TestGuardTurnsPanicIntoError(t *testing.T) {
	err := guard(func() error { panic("page 7 out of range") })
	if err == nil || !strings.Contains(err.Error(), "page 7 out of range") {
		t.Fatalf("got %v", err)
	}
}

func TestGuardPassesErrorsThrough(t *testing.T) {
	want := errors.New("no such table")
	if err := guard(func() error { return want }); err != want {
		t.Fatalf("got %v, want %v", err, want)
	}
	if err := guard(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}
