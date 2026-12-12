package core

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSchemaMigrationOptionRejectsBeforeFilesystemWork(t *testing.T) {
	for _, timeout := range []time.Duration{-time.Second, 0, 24*time.Hour + time.Nanosecond} {
		t.Run(timeout.String(), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "absent")
			store, err := Open(t.Context(), dir, WithSchemaMigrationTimeout(timeout))
			var failure *Error
			if store != nil || !errors.As(err, &failure) || failure.Code != "configuration_invalid" {
				t.Fatalf("invalid migration budget accepted: %v", err)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("invalid open option performed filesystem work", err)
			}
		})
	}
}
