// Package apiroutes records discovery metadata at the point a route is mounted.
// Classification affects metadata only, never routing or handler authorization.
package apiroutes

import (
	"net/http"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/benhook1013/FireController/internal/core"
)

// Registrar is implemented by both ServeMux and the production Recorder.
type Registrar interface {
	Handle(string, http.Handler)
	HandleFunc(string, func(http.ResponseWriter, *http.Request))
}

type classification string

const (
	client  classification = "client"
	public  classification = "public"
	private classification = "private"
)

// Client opts a supported scoped client operation into discovery.
func Client(mux Registrar) Registrar { return classified{mux, client} }

// Public opts an anonymous public-site operation into discovery.
func Public(mux Registrar) Registrar { return classified{mux, public} }

// Private explicitly excludes administrative, internal and compatibility routes.
func Private(mux Registrar) Registrar { return classified{mux, private} }

type classified struct {
	mux  Registrar
	kind classification
}

func (c classified) Handle(pattern string, handler http.Handler) {
	// An explicit exclusion is sticky across wrapper composition. Conflicting
	// discoverable kinds must not quietly advertise as whichever wraps last.
	mux, kind := c.mux, c.kind
	conflict := false
	for {
		inner, ok := mux.(classified)
		if !ok {
			break
		}
		if inner.kind == private {
			kind = private
		} else if kind != private && kind != inner.kind {
			conflict = true
		}
		mux = inner.mux
	}
	if conflict && kind != private {
		panic("apiroutes: conflicting discovery classifications: " + pattern)
	}
	if recorder, ok := mux.(*Recorder); ok {
		recorder.register(pattern, handler, kind)
		return
	}
	mux.Handle(pattern, handler)
}

func (c classified) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	if handler == nil {
		panic("apiroutes: nil handler")
	}
	c.Handle(pattern, http.HandlerFunc(handler))
}

// Route contains only the explicitly registered method and literal path template.
type Route struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// Index is static instance capability metadata, not a caller's grants or data.
type Index struct {
	Routes      []Route `json:"routes"`
	MethodScope string  `json:"method_scope"`
}

// Recorder owns its mux so production registrations cannot silently bypass it.
// Compose routes before serving; as with ServeMux, duplicate patterns panic.
type Recorder struct {
	mux    *http.ServeMux
	routes []Route
}

func New() *Recorder { return &Recorder{mux: http.NewServeMux()} }

func (r *Recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) { r.mux.ServeHTTP(w, req) }

func (r *Recorder) Handle(pattern string, handler http.Handler) { r.register(pattern, handler, "") }
func (r *Recorder) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	if handler == nil {
		panic("apiroutes: nil handler")
	}
	r.Handle(pattern, http.HandlerFunc(handler))
}

func (r *Recorder) register(pattern string, handler http.Handler, kind classification) {
	// ServeMux permits spaces or tabs after the method and an optional host.
	// Detect v1 registrations in all those forms rather than allowing alternate
	// pattern spellings to bypass the classification guard.
	method, path, host := "", pattern, ""
	explicit := false
	if i := strings.IndexAny(pattern, " \t"); i >= 0 {
		method, path, explicit = pattern[:i], strings.TrimLeft(pattern[i+1:], " \t"), true
	}
	if i := strings.IndexByte(path, '/'); i >= 0 {
		host, path = path[:i], path[i:]
	}
	// An empty segment is not a literal route component in ServeMux.
	// Refuse it before classifying or mounting the registration.
	if strings.Contains(path, "//") {
		panic("apiroutes: empty path segment: " + pattern)
	}
	v1 := path == "/api/v1" || strings.HasPrefix(path, "/api/v1/")
	first, rest, firstSeparator := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	second, _, _ := strings.Cut(rest, "/")
	decodedFirst, firstErr := url.PathUnescape(first)
	decodedSecond, secondErr := url.PathUnescape(second)
	decodedV1 := strings.HasPrefix(path, "/") && firstSeparator && firstErr == nil && secondErr == nil && decodedFirst == "api" && decodedSecond == "v1"
	wildcard := func(segment string) bool {
		return strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") && segment != "{$}"
	}
	apiNamespace := firstErr == nil && decodedFirst == "api"
	v1Segment := secondErr == nil && decodedSecond == "v1"
	// An unclassified API-namespace subtree or a version/path wildcard
	// cannot disguise a v1 registration. The ordinary "/" fallback stays
	// distinct from an API namespace route.
	coversV1 := apiNamespace && (wildcard(second) || path == "/api/" || firstSeparator && rest == "") ||
		wildcard(first) && (strings.HasSuffix(first, "...}") || firstSeparator && (rest == "" || v1Segment || wildcard(second)))
	// The catalogue is host-independent. Neither a private host-qualified
	// API route nor a host-qualified root may change how its paths resolve.
	matchesV1 := v1 || decodedV1 || coversV1
	if host != "" && (path == "/" || matchesV1) {
		panic("apiroutes: host-specific registration overlaps the API catalogue: " + pattern)
	}
	if matchesV1 && kind == "" {
		panic("apiroutes: unclassified v1 registration: " + pattern)
	}
	advertise := kind == client || kind == public
	if advertise && (!v1 || !explicit || method == "" || host != "" || strings.ContainsAny(method, " \t\r\n") || !strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/")) {
		panic("apiroutes: discovery requires an explicit v1 method and exact path template: " + pattern)
	}
	// Named multi-segment wildcards describe a subtree, not an exact template.
	if advertise {
		if !utf8.ValidString(path) {
			panic("apiroutes: discovery requires a UTF-8 path template: " + pattern)
		}
		if strings.ContainsFunc(path, func(r rune) bool { return r <= ' ' || r == '\x7f' || r == '?' || r == '#' }) {
			panic("apiroutes: discovery requires escaped ASCII controls, spaces, query and fragment delimiters: " + pattern)
		}
		for _, segment := range strings.Split(path, "/") {
			if segment == "{$}" { // ServeMux terminal slash syntax, not a literal.
				continue
			}
			if wildcard(segment) {
				if strings.HasSuffix(segment, "...}") {
					panic("apiroutes: discovery cannot advertise a subtree: " + pattern)
				}
				continue
			}
			decoded, err := url.PathUnescape(segment)
			if err != nil {
				panic("apiroutes: discovery requires valid URL escapes: " + pattern)
			}
			// URL clients normalize dot segments before sending the request.
			if decoded == "." || decoded == ".." {
				panic("apiroutes: discovery cannot advertise a dot segment: " + pattern)
			}
			// Preserve the registered segment spelling, including escapes
			// such as %2F that may carry a segment boundary in RawPath.
			if (&url.URL{Path: decoded, RawPath: segment}).EscapedPath() != segment {
				panic("apiroutes: discovery requires URL-escaped path literals: " + pattern)
			}
		}
	}
	// Mount first: invalid/conflicting registrations cannot leave stale metadata.
	r.mux.Handle(pattern, handler)
	if advertise {
		// The terminal wildcard pins matching to the trailing slash; it
		// is ServeMux syntax, not a request path segment.
		if strings.HasSuffix(path, "/{$}") {
			path = strings.TrimSuffix(path, "{$}")
		}
		r.routes = append(r.routes, Route{method, path})
	}
}

func (r *Recorder) Index() Index {
	routes := append([]Route{}, r.routes...)
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Path == routes[j].Path {
			return routes[i].Method < routes[j].Method
		}
		return routes[i].Path < routes[j].Path
	})
	return Index{Routes: routes, MethodScope: "The index lists explicit methods. GET handlers determine implicit HEAD behavior. Each route enforces its existing permissions and configuration."}
}

// RegisterIndex uses the same authentication entry point as GET /api/v1/instance.
func RegisterIndex(r *Recorder, store *core.Store) {
	Client(r).HandleFunc("GET /api/v1", func(w http.ResponseWriter, req *http.Request) {
		if _, err := store.Authenticate(req); err != nil {
			core.WriteError(w, err)
			return
		}
		core.WriteJSON(w, http.StatusOK, r.Index())
	})
}
