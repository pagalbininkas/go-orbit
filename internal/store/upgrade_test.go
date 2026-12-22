package store

import (
	"errors"
	"strings"
	"testing"
)

// A failed read-only check says what to run.
func TestReadError(t *testing.T) {
	cause := errors.New("boom")
	err := readError("orbit.db", cause)
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "read-only check failed") || !strings.Contains(err.Error(), "orbit migrate") {
		t.Fatal(err)
	}
}
