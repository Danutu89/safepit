//go:build !linux

package transport

import (
	"context"
	"testing"
)

func TestVsockStub(t *testing.T) {
	if _, err := Listen("vsock:10000"); err != ErrVsockUnsupported {
		t.Fatalf("want ErrVsockUnsupported, got %v", err)
	}
	if _, err := Dial(context.Background(), "vsock:2:10001"); err != ErrVsockUnsupported {
		t.Fatalf("dial vsock: want ErrVsockUnsupported, got %v", err)
	}
}
