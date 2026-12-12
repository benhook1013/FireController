package offsite

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOffsiteUploadAbsenceExitIsTransportFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX transport fixture")
	}
	for _, code := range []int{3, 4} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			f := newFixture(t)
			f.bundle(t)
			// A missing-file exit is not proof of absence; the configured fixture
			// answers only the exact archive inspection with a successful empty list.
			script := fmt.Sprintf(`#!/bin/sh
while [ "$#" -gt 0 ] && [ "$1" != lsjson ]; do shift; done
if [ "$#" = 9 ] && [ "$2" = 'cloud:fixture' ] && [ "$3" = --max-depth ] && [ "$4" = 1 ] &&
   [ "$5" = --ignore-case ] && [ "$6" = --include ] && [ "$7" = '/archive.tar.gz' ] &&
   [ "$8" = --include ] && [ "$9" = '/archive.tar.gz/' ]; then
  printf '[]'
  exit 0
fi
printf 'PRIVATE_UPLOAD_ERROR' >&2
exit %d
`, code)
			if err := os.WriteFile(f.c.RcloneBinary, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f.c.RcloneConfig, []byte("synthetic configuration"), 0600); err != nil {
				t.Fatal(err)
			}
			tr, err := newTransport(f.c, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			err = tr.put(t.Context(), filepath.Join(t.TempDir(), "upload"), "cloud:fixture/archive.tar.gz")
			wantCode(t, err, "offsite_transport_failed")
			if errors.Is(err, notFound) || strings.Contains(err.Error(), "PRIVATE_UPLOAD_ERROR") {
				t.Fatal("upload error retained absence meaning or provider text", err)
			}
			if _, err = tr.read(t.Context(), "cloud:fixture/receipt.json"); !errors.Is(err, notFound) {
				t.Fatal("missing remote read changed meaning", err)
			}
			if err = tr.get(t.Context(), "cloud:fixture/archive.tar.gz", filepath.Join(t.TempDir(), "download")); !errors.Is(err, notFound) {
				t.Fatal("missing download changed meaning", err)
			}
			if err = tr.remove(t.Context(), "cloud:fixture/archive.tar.gz"); err != nil {
				t.Fatal("already absent deletion stopped succeeding", err)
			}
			_, err = push(t.Context(), f.c, nil)
			wantCode(t, err, "offsite_transport_failed")
			s := state(t, f.c)
			if s.LastAttempt == nil || s.LastAttempt.State != "failed" || s.LastAttempt.Reason != "offsite_transport_failed" || s.Pending == nil || s.LastSuccess != nil || len(s.Owned) != 0 {
				t.Fatal("upload failure lost safe diagnostic or original pending work", s)
			}
		})
	}
}
