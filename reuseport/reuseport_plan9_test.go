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
	var errNoReusePort *ErrNoReusePort
	if !errors.As(err, &errNoReusePort) {
		t.Fatalf("expected *ErrNoReusePort, got %v", err)
	}
}
