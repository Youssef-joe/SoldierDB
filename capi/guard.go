package main

import "fmt"

// guard runs fn and turns a panic into an error. A Go panic that reaches C ends
// the host process, so every call into the engine goes through here.
func guard(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error: %v", r)
		}
	}()
	return fn()
}
