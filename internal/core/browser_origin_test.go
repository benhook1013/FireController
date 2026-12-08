package core

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBrowserSessionOriginRequiresActualExactServingOrigin(t *testing.T) {
	for _, test := range []struct {
		name, host, origin, site string
		required, valid          bool
	}{
		{"optional_absent", "localhost", "", "", false, true},
		{"required_absent", "localhost", "", "", true, false},
		{"loopback", "localhost:41574", "http://localhost:41574", "same-origin", true, true},
		{"loopback_ipv6", "[::1]:41574", "http://[::1]:41574", "same-origin", true, true},
		{"proxy_https", "controller.example", "https://controller.example", "same-origin", true, true},
		{"proxy_http", "controller.example", "http://controller.example", "same-origin", true, false},
		{"port", "localhost:41574", "http://localhost", "same-origin", true, false},
		{"cross_site", "localhost", "http://localhost", "cross-site", true, false},
		{"same_site_other_origin", "controller.example", "https://sibling.example", "same-site", true, false},
		{"null", "localhost", "null", "", true, false},
		{"path", "localhost", "http://localhost/", "", true, false},
		{"user", "localhost", "http://user@localhost", "", true, false},
		{"query", "localhost", "http://localhost?", "", true, false},
		{"fragment", "localhost", "http://localhost#", "", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "http://"+test.host+"/", nil)
			if test.origin != "" {
				r.Header.Set("Origin", test.origin)
			}
			if test.site != "" {
				r.Header.Set("Sec-Fetch-Site", test.site)
			}
			r.Header.Set("X-Forwarded-Host", "localhost")
			r.Header.Set("X-Forwarded-Proto", "http")
			err := BrowserSessionOrigin(r, test.required)
			if (err == nil) != test.valid {
				t.Fatal("origin boundary mismatch", err)
			}
		})
	}
	for _, header := range []string{"Origin", "Sec-Fetch-Site"} {
		r := httptest.NewRequest("POST", "http://localhost/", nil)
		r.Header.Set("Origin", "http://localhost")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Add(header, r.Header.Get(header))
		browserCoreCode(t, BrowserSessionOrigin(r, true), "forbidden")
	}
}

func TestBrowserSessionMutationAllowlistDoesNotGrowWithOtherHandlers(t *testing.T) {
	for _, test := range []struct {
		method, tail string
		allowed      bool
	}{
		{"POST", "messages", true}, {"POST", "messages/msg_123/seen", true}, {"POST", "messages/msg_123/ack", true}, {"PUT", "presentation", true},
		{"POST", "jobs", false}, {"PUT", "jobs/job_123", false}, {"POST", "workers", false},
		{"POST", "workers/worker_123/retire", true}, {"POST", "workers/retained%20worker/retire", true},
		{"POST", "workers/team%231/retire", true},
		{"POST", "workers/worker_123/rename", true}, {"POST", "workers/retained%20worker/rename", false},
		{"POST", "workers/team/worker/retire", false}, {"POST", "workers/ops%5Cwest/retire", false},
		{"POST", "workers/ops%5Cwest/rename", false}, {"POST", "workers/retained%20worker/retirement", false},
		{"POST", "credentials", false}, {"POST", "publication", false}, {"POST", "review-source/refresh", false},
		{"POST", "messages/msg_123/delete", false}, {"DELETE", "messages/msg_123", false},
		{"POST", "messages/msg_123/ack/extra", false}, {"PUT", "presentation/history", false},
		{"PATCH", "presentation", false}, {"POST", "browser-session", false},
	} {
		r := httptest.NewRequest(test.method, "http://localhost/api/v1/projects/project/"+test.tail, nil)
		if browserMutationAllowed(r, "project") != test.allowed || browserMutationAllowed(r, "other") {
			t.Fatalf("unexpected cookie route admission: %s %s", test.method, test.tail)
		}
	}
}

func TestBrowserSchedulingAllowlistAdmitsCanonicalRoutes(t *testing.T) {
	for _, path := range []string{"reviews/scheduling", "reviews/pulls/1/scheduling", "reviews/pulls/2147483647/scheduling"} {
		r := httptest.NewRequest(http.MethodPost, "http://localhost/api/v1/projects/project/"+path, nil)
		if !browserMutationAllowed(r, "project") {
			t.Fatalf("canonical scheduling route was not admitted: %s", path)
		}
	}
}

func TestBrowserQueueRoutesRequireOwningHandlerSupport(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		allowed      bool
	}{
		{http.MethodPost, "reviews/queue-sorting", false},
		{http.MethodPost, "reviews/queue-priority", false},
		{http.MethodPost, "reviews/queue-sorting/history", false},
		{http.MethodPut, "reviews/queue-priority", false},
		{http.MethodPost, "reviews/execution/configuration", false},
	} {
		r := httptest.NewRequest(tc.method, "http://localhost/api/v1/projects/project/"+tc.path, nil)
		if got := browserMutationAllowed(r, "project"); got != tc.allowed {
			t.Fatal(tc.method, tc.path, got)
		}
	}
}

func TestUnavailableBrowserQueueRoutesRefuseEvenWritableScopes(t *testing.T) {
	s, _, _ := streamFixture(t)
	if _, err := s.DB().Exec(`INSERT INTO projects VALUES('other','Other',2,'synthetic/other');
		INSERT INTO project_handles VALUES('project','project'),('other','other');
		INSERT INTO workers VALUES('other','worker','Other worker');
		INSERT INTO grants(credential_id,project_id,can_read,can_write) VALUES('credential','other',1,1);`); err != nil {
		t.Fatal(err)
	}
	otherID := "cccccccccccccccccccccccccccccccc"
	issue := httptest.NewRequest(http.MethodPost, "http://localhost/api/v1/projects/other/browser-session", nil)
	issue.SetPathValue("project_id", "other")
	issue.Header.Set("Authorization", "Bearer synthetic-core-stream-token-1234567")
	issue.Header.Set("X-FC-Instance", s.InstanceID())
	otherSession, otherCookie, err := s.CreateBrowserSessionWithOptions(issue, otherID, true, false)
	if err != nil || !otherSession.AllowWrites || otherSession.ProjectID != "other" {
		t.Fatalf("second project did not issue a writable session: %+v %v", otherSession, err)
	}
	writableID, writable := browserCoreWritableSession(t, s)
	readOnlyID, readOnly := browserCoreSession(t, s)
	for _, fixture := range []struct {
		project, id string
		cookie      *http.Cookie
	}{{"project", writableID, writable}, {"other", otherID, otherCookie}} {
		r := browserCoreWriteRequest(s, fixture.id, fixture.cookie)
		r.URL.Path = "/api/v1/projects/" + fixture.project + "/messages"
		r.SetPathValue("project_id", fixture.project)
		scope, err := s.Scope(r, "write")
		if err != nil || scope.ProjectID != fixture.project || scope.WorkerID != "worker" || scope.readOnly || scope.sessionProject != fixture.project {
			t.Fatalf("expected writable project and worker scope before route refusal: %+v %v", scope, err)
		}
	}
	for _, path := range []string{"reviews/queue-sorting", "reviews/queue-priority"} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				name, project, origin, id string
				cookie                    *http.Cookie
			}{
				{"same-origin writable", "project", "http://localhost", writableID, writable},
				{"second project writable", "other", "http://localhost", otherID, otherCookie},
				{"read-only", "project", "http://localhost", readOnlyID, readOnly},
				{"different project", "other", "http://localhost", writableID, writable},
				{"missing origin", "project", "", writableID, writable},
			} {
				t.Run(tc.name, func(t *testing.T) {
					r := browserCoreWriteRequest(s, tc.id, tc.cookie)
					r.URL.Path = "/api/v1/projects/" + tc.project + "/" + path
					r.SetPathValue("project_id", tc.project)
					if tc.origin == "" {
						r.Header.Del("Origin")
					}
					_, err := s.Scope(r, "write")
					browserCoreCode(t, err, "forbidden")
				})
			}
		})
	}
}

func TestBrowserAllowlistMatchesRegisteredSegmentBoundaries(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/projects/{project}/workers/{worker}/retire", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	for _, tt := range []struct{ path, project string }{
		{"/api/v1/projects/demo/workers/retained%20worker/retire", "demo"},
		{"/api/v1/projects/demo/workers/team%231/retire", "demo"},
		{"/api/v1/projects/demo/workers/ops%25west/retire", "demo"},
		{"/api/v1/projects/demo/workers/team%3F1/retire", "demo"},
		{"/api/v1/projects/demo/workers/worker-1/retire", "demo"},
		{"/api/v1/projects/demo%20name/workers/worker-1/retire", "demo name"},
	} {
		r := httptest.NewRequest(http.MethodPost, "http://localhost"+tt.path, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusNoContent || !browserMutationAllowed(r, tt.project) {
			t.Fatalf("ordinary registered route admission disagreed for %s", tt.path)
		}
	}
}

func TestBrowserRetirementAllowlistMatchesDecodedLiterals(t *testing.T) {
	for _, tt := range []struct{ path, worker string }{
		{"/api/v1/projects/demo/workers/team%2Fworker/retire", "team/worker"},
		{"/%61pi/%761/%70rojects/demo/%77orkers/team%2Fworker/%72etire", "team/worker"},
		{"/api/v1/projects/demo/workers/team%2F%2Fworker/retire", "team//worker"},
		{"/api/v1/projects/demo/workers/shift%09lead/retire", "shift\tlead"},
		{"/api/v1/projects/demo/workers/team%3F1/retire", "team?1"},
		{"/api/v1/projects/demo/workers/ops%5Cwest/retire", `ops\west`},
		{"/api/v1/projects/demo/workers/team%2Fops%5cwest/retire", `team/ops\west`},
	} {
		t.Run(tt.worker+" "+tt.path, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/v1/projects/{project_id}/workers/{worker_id}/retire", func(w http.ResponseWriter, r *http.Request) {
				if got := r.PathValue("worker_id"); got != tt.worker {
					t.Fatalf("retirement matched the wrong worker: %q", got)
				}
				if !browserMutationAllowed(r, "demo") || browserMutationAllowed(r, "other") {
					t.Fatalf("retirement route admission disagreed for %s", tt.path)
				}
				if strings.Contains(tt.worker, `\`) {
					r.SetPathValue("worker_id", "different-worker")
					if browserMutationAllowed(r, "demo") {
						t.Fatal("retirement admitted a mismatched retained identity")
					}
				}
				w.WriteHeader(http.StatusNoContent)
			})
			r := httptest.NewRequest(http.MethodPost, "http://localhost"+tt.path, nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent {
				t.Fatalf("retirement route not matched: %s", tt.path)
			}
		})
	}
}

func TestBrowserRouteSegmentsKeepEscapedDelimitersLocal(t *testing.T) {
	got := browserRouteSegments("/ordinary/label%3Fone/child")
	if len(got) != 4 || got[2] != "label?one" || got[3] != "child" {
		t.Fatalf("escaped path data lost its original segment: %q", got)
	}
	if got := browserRouteSegments("/ordinary/label%2Fone/child"); got != nil {
		t.Fatalf("encoded path separator accepted: %q", got)
	}
}
