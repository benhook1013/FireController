package reviewprovider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestConditionalSnapshotRestoresOnlyForTheSameCredential(t *testing.T) {
	var conditional, full atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			conditional.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		full.Add(1)
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "cache", "capability.gob")
	first := testGitHub(server, "secret")
	if first.LoadConditional(path) != 0 {
		t.Fatal("missing snapshot must start empty")
	}
	if _, err := first.IssueComments(context.Background(), "owner/repo", 1); err != nil {
		t.Fatal(err)
	}
	if err := first.SaveConditional(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("snapshot must be owner-only", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		token    string
		file     []byte
		restored bool
	}{
		{"same credential", "secret", data, true},
		{"other credential", "other", data, false},
		{"truncated", "secret", data[:len(data)/2], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, tc.file, 0o600); err != nil {
				t.Fatal(err)
			}
			conditional.Store(0)
			full.Store(0)
			g := testGitHub(server, tc.token)
			if got := g.LoadConditional(path) > 0; got != tc.restored {
				t.Fatal("restored", got)
			}
			if _, err := g.IssueComments(context.Background(), "owner/repo", 1); err != nil {
				t.Fatal(err)
			}
			if tc.restored != (conditional.Load() == 1 && full.Load() == 0) {
				t.Fatal("conditional", conditional.Load(), "full", full.Load())
			}
		})
	}
}
