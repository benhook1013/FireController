package apiroutes

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestRegistrationParity(t *testing.T) {
	r := New()
	h := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Matched-ID", req.PathValue("job_id"))
		w.WriteHeader(204)
	})
	Client(r).Handle("POST /api/v1/projects/{project_id}/jobs", h)
	Public(r).HandleFunc("GET /api/v1/public/projects/{slug}", h)
	Client(r).Handle("GET /api/v1/projects/{project_id}/jobs/{job_id}", h)
	Private(r).Handle("DELETE /api/v1/private/{job_id}", h)
	r.Handle("GET /healthz", h)
	// The catalogue order is path then method, independently of registration order.
	want := []Route{{"POST", "/api/v1/projects/{project_id}/jobs"}, {"GET", "/api/v1/projects/{project_id}/jobs/{job_id}"}, {"GET", "/api/v1/public/projects/{slug}"}}
	if !reflect.DeepEqual(r.Index().Routes, want) {
		t.Fatalf("index = %#v", r.Index())
	}
	for _, route := range r.Index().Routes {
		path := strings.NewReplacer("{project_id}", "synthetic-project", "{job_id}", "synthetic-job", "{slug}", "synthetic-public").Replace(route.Path)
		req := httptest.NewRequest(route.Method, path, nil)
		_, pattern := r.mux.Handler(req)
		if pattern != route.Method+" "+route.Path {
			t.Fatalf("advertised %v matched %q", route, pattern)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 204 {
			t.Fatalf("%v: %d", route, w.Code)
		}
		if strings.Contains(route.Path, "{job_id}") && w.Header().Get("Matched-ID") != "synthetic-job" {
			t.Fatal("path values changed")
		}
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"DELETE", "/api/v1/private/job", 204},
		{"GET", "/healthz", 204},
		{"PUT", "/api/v1/projects/project/jobs", 405},
		{"GET", "/api/v1/projects/project/jobs/job/extra", 404},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.status {
			t.Fatalf("%s %s = %d", tc.method, tc.path, w.Code)
		}
	}
	copy := r.Index()
	copy.Routes[0].Path = "changed"
	if !reflect.DeepEqual(r.Index().Routes, want) {
		t.Fatal("caller changed recorder metadata")
	}
}

func TestTerminalSlashRouteAdvertisesItsRequestPath(t *testing.T) {
	r := New()
	Client(r).HandleFunc("GET /api/v1/status/{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	want := []Route{{"GET", "/api/v1/status/"}}
	if !reflect.DeepEqual(r.Index().Routes, want) {
		t.Fatalf("index = %#v, want %#v", r.Index().Routes, want)
	}
	for path, status := range map[string]int{
		r.Index().Routes[0].Path: http.StatusNoContent,
		"/api/v1/status/child":   http.StatusNotFound,
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != status {
			t.Fatalf("GET %s returned %d, want %d", path, w.Code, status)
		}
	}
}

func TestDiscoverablePathLiteralEscapes(t *testing.T) {
	r := New()
	h := func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Matched-ID", req.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	}
	for _, tc := range []struct{ pattern, request string }{
		{"GET /api/v1/%/{id}", "/api/v1/%25/item"},
		{"GET /api/v1/status?mode=compact", "/api/v1/status%3Fmode=compact"},
		{"GET /api/v1/status#overview", "/api/v1/status%23overview"},
		{"GET /api/v1/team space", "/api/v1/team%20space"},
		{"GET /api/v1/control\x00", "/api/v1/control%00"},
		{"GET /api/v1/control\x1f", "/api/v1/control%1F"},
		{"GET /api/v1/control\x7f", "/api/v1/control%7F"},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			func() {
				defer func() {
					if recover() == nil {
						t.Error("malformed literal registered")
					}
				}()
				Client(r).HandleFunc(tc.pattern, h)
			}()
			if _, pattern := r.mux.Handler(httptest.NewRequest("GET", tc.request, nil)); pattern != "" || len(r.Index().Routes) != 0 {
				t.Fatal("malformed literal was mounted or advertised")
			}
		})
	}
	Public(r).HandleFunc("GET /api/v1/%25%3F%23/{id}", h)
	Client(r).HandleFunc("GET /api/v1/team%20space", h)
	Client(r).HandleFunc("GET /api/v1/control%00%1F%7F", h)
	want := []Route{{"GET", "/api/v1/%25%3F%23/{id}"}, {"GET", "/api/v1/control%00%1F%7F"}, {"GET", "/api/v1/team%20space"}}
	if got := r.Index().Routes; !reflect.DeepEqual(got, want) {
		t.Fatalf("index = %#v, want %#v", got, want)
	}
	res := httptest.NewRecorder()
	r.ServeHTTP(res, httptest.NewRequest("GET", strings.Replace(want[0].Path, "{id}", "item", 1), nil))
	if res.Code != http.StatusNoContent || res.Header().Get("Matched-ID") != "item" {
		t.Fatalf("valid escaped literal and named parameter did not route: %d %q", res.Code, res.Header().Get("Matched-ID"))
	}
	for _, route := range want[1:] {
		res = httptest.NewRecorder()
		r.ServeHTTP(res, httptest.NewRequest("GET", route.Path, nil))
		if res.Code != http.StatusNoContent {
			t.Fatalf("valid escaped literal %q did not route: %d", route.Path, res.Code)
		}
	}
}

func TestAdvertisedEncodedLiteralSegments(t *testing.T) {
	r := New()
	const template = "/api/v1/r%C3%A9sum%C3%A9/help%2Ffaq/{id}"
	Client(r).HandleFunc("GET "+template, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Matched-ID", req.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	})
	got := r.Index().Routes
	if len(got) != 1 || got[0] != (Route{"GET", template}) {
		t.Fatalf("index = %#v", got)
	}
	response := httptest.NewRecorder()
	r.ServeHTTP(response, httptest.NewRequest(got[0].Method, strings.Replace(got[0].Path, "{id}", "guide", 1), nil))
	if response.Code != http.StatusNoContent || response.Header().Get("Matched-ID") != "guide" {
		t.Fatalf("advertised template returned %d, matched %q", response.Code, response.Header().Get("Matched-ID"))
	}
}

func TestClassificationFailsClosed(t *testing.T) {
	for _, pattern := range []string{"GET /api/v1", "GET /api/v1/new", "GET /%61pi/%76%31/new", "/api/v1/new", "GET\t/api/v1/new", "GET synthetic.example/api/v1/new", "synthetic.example/api/v1/new", "GET /api/{version}/new", "GET /api/{tail...}", "GET /{group}/v1/new", "GET /api/"} {
		t.Run(pattern, func(t *testing.T) {
			r := New()
			defer func() {
				if recover() == nil {
					t.Fatal("unclassified v1 route accepted")
				}
				if len(r.Index().Routes) != 0 {
					t.Fatal("failed registration advertised")
				}
				for _, path := range []string{"/api/v1", "/api/v1/new"} {
					if _, matched := r.mux.Handler(httptest.NewRequest(http.MethodGet, "http://synthetic.example"+path, nil)); matched != "" {
						t.Fatalf("failed registration mounted %q for %s", matched, path)
					}
				}
			}()
			r.HandleFunc(pattern, func(http.ResponseWriter, *http.Request) {})
		})
	}
	for _, pattern := range []string{"/api/v1/new", "GET /healthz", "GET /api/v1/new/", "GET /api/v1/new/{broken", "GET /api/v1/new/{rest...}"} {
		t.Run("invalid "+pattern, func(t *testing.T) {
			r := New()
			defer func() {
				if recover() == nil {
					t.Fatal("invalid advertisement accepted")
				}
				if len(r.Index().Routes) != 0 {
					t.Fatal("stale advertisement")
				}
				if pattern == "GET /api/v1/new/{rest...}" {
					req := httptest.NewRequest(http.MethodGet, "/api/v1/new/a/b", nil)
					if _, matched := r.mux.Handler(req); matched != "" {
						t.Fatalf("rejected advertisement still matched %q", matched)
					}
				}
			}()
			Client(r).HandleFunc(pattern, func(http.ResponseWriter, *http.Request) {})
		})
	}
	r := New()
	Client(r).HandleFunc("GET /api/v1/new", func(http.ResponseWriter, *http.Request) {})
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("duplicate accepted")
			}
		}()
		Client(r).HandleFunc("GET /api/v1/new", func(http.ResponseWriter, *http.Request) {})
	}()
	if len(r.Index().Routes) != 1 {
		t.Fatal("duplicate left stale advertisement")
	}
}

func TestPrivateRegistrationRemainsExcludedWhenComposed(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(Registrar) Registrar
	}{
		{"private outside", func(r Registrar) Registrar { return Private(Client(r)) }},
		{"private inside", func(r Registrar) Registrar { return Public(Private(r)) }},
		{"private with mixed wrappers", func(r Registrar) Registrar { return Client(Public(Private(r))) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New()
			tc.wrap(r).HandleFunc("GET /api/v1/example", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
			if len(r.Index().Routes) != 0 {
				t.Fatal("explicit private classification was lost")
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/example", nil))
			if w.Code != http.StatusNoContent {
				t.Fatal("private classification changed handler registration")
			}
		})
	}
}

func TestConflictingDiscoveryClassificationDoesNotMount(t *testing.T) {
	r := New()
	defer func() {
		if recover() == nil {
			t.Error("conflicting classification accepted")
		}
		req := httptest.NewRequest("GET", "/api/v1/example", nil)
		if _, pattern := r.mux.Handler(req); pattern != "" || len(r.Index().Routes) != 0 {
			t.Fatal("conflicting registration mounted or advertised")
		}
	}()
	Client(Public(r)).HandleFunc("GET /api/v1/example", func(http.ResponseWriter, *http.Request) {})
}

func TestPrivateSubtreeRemainsMountedButUndiscoverable(t *testing.T) {
	r := New()
	Private(r).HandleFunc("GET /api/v1/example/{tail...}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	v := httptest.NewRecorder()
	r.ServeHTTP(v, httptest.NewRequest("GET", "/api/v1/example/a/b", nil))
	if v.Code != http.StatusNoContent || len(r.Index().Routes) != 0 {
		t.Fatalf("private subtree should route without discovery: status %d, index %#v", v.Code, r.Index())
	}
}
