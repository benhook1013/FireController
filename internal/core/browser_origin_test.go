package core

import (
	"net/http"
	"net/http/httptest"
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
		{"POST", "workers/worker_123/rename", true}, {"POST", "workers/retained%20worker/rename", false},
		{"POST", "workers/team/worker/retire", false}, {"POST", "workers/retained%20worker/retirement", false},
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

func TestQueueSortingBrowserRouteIsNarrow(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		allowed      bool
	}{
		{http.MethodPost, "reviews/queue-sorting", true},
		{http.MethodPost, "reviews/queue-priority", true},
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

func TestQueueSortingBrowserRoutesHonorWriteScope(t *testing.T) {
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
	for _, path := range []string{"reviews/queue-sorting", "reviews/queue-priority"} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				name, project, origin, id string
				cookie                    *http.Cookie
				allowed                   bool
			}{
				{"same-origin writable", "project", "http://localhost", writableID, writable, true},
				{"second project writable", "other", "http://localhost", otherID, otherCookie, true},
				{"read-only", "project", "http://localhost", readOnlyID, readOnly, false},
				{"different project", "other", "http://localhost", writableID, writable, false},
				{"missing origin", "project", "", writableID, writable, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					r := browserCoreWriteRequest(s, tc.id, tc.cookie)
					r.URL.Path = "/api/v1/projects/" + tc.project + "/" + path
					r.SetPathValue("project_id", tc.project)
					if tc.origin == "" {
						r.Header.Del("Origin")
					}
					scope, err := s.Scope(r, "write")
					if tc.allowed {
						if err != nil || scope.ProjectID != tc.project || scope.WorkerID != "worker" || scope.readOnly || scope.sessionProject != tc.project {
							t.Fatalf("expected writable project and worker scope: %+v %v", scope, err)
						}
					} else if err == nil {
						t.Fatal("disallowed write scope was admitted")
					}
				})
			}
		})
	}
}
