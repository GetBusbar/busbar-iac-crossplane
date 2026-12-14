package main

import (
	"strings"
	"testing"
)

// assertRegistrationClash retries registration in the process that registered
// the controllers initially. The global names must remain reserved.
func assertRegistrationClash(t *testing.T, want string, register func() error) {
	t.Helper()
	for range 2 {
		if err := register(); err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Fatalf("repeated controller registration returned %v, want %q", err, want)
		}
	}
}
