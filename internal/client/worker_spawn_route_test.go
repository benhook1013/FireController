package client_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/client"
	"github.com/FireController-FireDevOps/FireController/internal/core"
)

func TestNextWorkerLaunchRecognizesOnlyMissingRoute(t *testing.T) {
	for _, tc := range []struct {
		name, code, message, want string
		status                    int
	}{
		{name: "browser fallback", code: "not_found", message: "This browser resource is unavailable.", status: 404, want: "unsupported_operation"},
		{name: "API fallback", code: "not_found", message: "This API capability is unavailable.", status: 404, want: "unsupported_operation"},
		{name: "plain router fallback", status: 404, want: "unsupported_operation"},
		{name: "project missing", code: "not_found", message: "The selected project is unavailable.", status: 404, want: "not_found"},
		{name: "access refused", code: "forbidden", message: "Check project access.", status: 403, want: "forbidden"},
		{name: "empty successful queue", status: 200},
		{name: "pending launch", status: 200, message: "worker_launch_fixture"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/instance" {
					handshake(w)
					return
				}
				if tc.status == 200 {
					write(w, 200, map[string]string{"launch_id": tc.message})
				} else if tc.code == "" {
					http.NotFound(w, r)
				} else {
					core.WriteError(w, core.Fail(tc.code, tc.message, tc.status))
				}
			}))
			defer service.Close()

			launch, err := newClient(t, service).NextWorkerLaunch(t.Context(), "host")
			if tc.want == "" {
				if err != nil || launch != tc.message {
					t.Fatalf("unexpected successful queue read: %q, %v", launch, err)
				}
				return
			}
			var failure *client.Error
			if !errors.As(err, &failure) || failure.Code != tc.want || failure.Status != tc.status {
				t.Fatalf("got %v, want %d %s", err, tc.status, tc.want)
			}
		})
	}
}
