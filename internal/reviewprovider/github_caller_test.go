package reviewprovider

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type callerRoundTripper func(*http.Request) (*http.Response, error)

func (f callerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestHistoryImportCallerReachesProviderTransport(t *testing.T) {
	testCases := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"history attribution", WithGitHubCaller(t.Context(), "history_import"), "history_import"},
		{"unknown leaves prior attribution", WithGitHubCaller(WithGitHubCaller(t.Context(), "history_import"), "unrecognized"), "history_import"},
		{"unknown is not recorded", WithGitHubCaller(t.Context(), "unrecognized"), ""},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g, err := NewGitHub("")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			g.httpClient.Transport = callerRoundTripper(func(req *http.Request) (*http.Response, error) {
				calls++
				caller, _ := req.Context().Value(githubCallerKey{}).(string)
				if caller != tc.want {
					t.Errorf("provider request caller = %q, want %q", caller, tc.want)
				}
				for _, values := range req.Header {
					for _, value := range values {
						if value == "history_import" || value == "unrecognized" {
							t.Error("local caller attribution leaked into outgoing headers")
						}
					}
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"id":123,"full_name":"owner/repo","default_branch":"main"}`)),
					Header:     make(http.Header),
				}, nil
			})
			repo, err := g.Repository(tc.ctx, 123)
			if err != nil || repo.ID != 123 || calls != 1 {
				t.Fatalf("provider read changed: repository=%+v calls=%d err=%v", repo, calls, err)
			}
		})
	}
}
