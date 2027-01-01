package reuseport

import (
	"errors"
	"testing"
)

func TestListenNoReusePort(t *testing.T) {
	t.Parallel()

	ln, err := Listen("tcp4", "localhost:0")
	if ln != nil {
		ln.Close()
		t.Fatal("expected no listener")
	}
	if _, ok := errors.AsType[*ErrNoReusePort](err); !ok {
		t.Fatalf("expected *ErrNoReusePort, got %v", err)
	}
}
