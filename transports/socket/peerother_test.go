//go:build !darwin && !linux

package socket

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestUnsupported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	if _, err := Listen(path); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Listen: %v", err)
	}
	if _, err := Dial(context.Background(), path); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Dial: %v", err)
	}
}
