package core

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// BrowserSessionOrigin checks the actual serving origin, without trusting
// forwarding headers. Connection/logout allow non-browser clients to omit
// Origin; cookie-authenticated domain mutations require it.
func BrowserSessionOrigin(r *http.Request, required bool) error {
	bad := Fail("forbidden", "Browser session requests must use the same origin.", 403)
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(sites) > 1 || len(sites) == 1 && sites[0] != "same-origin" && sites[0] != "same-site" && sites[0] != "none" {
		return bad
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 && !required {
		return nil
	}
	if len(origins) != 1 {
		return bad
	}
	origin, err := url.Parse(origins[0])
	scheme := "https"
	if BrowserSessionLocalHTTP(r) {
		scheme = "http"
	}
	if err != nil || strings.ContainsAny(origins[0], "?#") || origin.Scheme != scheme || !strings.EqualFold(origin.Host, r.Host) || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" || origin.Opaque != "" || origin.ForceQuery {
		return bad
	}
	return nil
}

// browserMutationAllowed is deliberately an allowlist independent of original
// credential authority. Newly registered handlers do not gain cookie access.
func browserMutationAllowed(r *http.Request, project string) bool {
	base := "/api/v1/projects/" + project + "/"
	if r.Method == http.MethodPut {
		return r.URL.Path == base+"presentation"
	}
	if r.Method != http.MethodPost {
		return false
	}
	if r.URL.Path == base+"messages" {
		return true
	}
	if r.URL.Path == base+"reviews/scheduling" || r.URL.Path == base+"reviews/queue-sorting" || r.URL.Path == base+"reviews/queue-priority" {
		return true
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, base), "/")
	if strings.HasPrefix(r.URL.Path, base) && len(parts) == 4 && parts[0] == "reviews" && parts[1] == "pulls" && parts[3] == "scheduling" {
		pull, err := strconv.ParseInt(parts[2], 10, 32)
		return err == nil && pull > 0 && strconv.FormatInt(pull, 10) == parts[2]
	}
	if strings.HasPrefix(r.URL.Path, base) && len(parts) == 3 && parts[0] == "workers" {
		switch parts[2] {
		case "retire":
			// Earlier layouts retain opaque worker IDs. Use the retained
			// worker bounds and keep the ID within one safe path segment.
			id := parts[1]
			return id != "." && id != ".." && !strings.ContainsAny(id, "/\\%?#") && ValidateWorkerPresenceIDs(parts[1:2]) == nil
		case "rename":
			return browserRouteIdentity.MatchString(parts[1])
		}
	}
	return strings.HasPrefix(r.URL.Path, base) && len(parts) == 3 && parts[0] == "messages" && browserRouteIdentity.MatchString(parts[1]) && (parts[2] == "seen" || parts[2] == "ack")
}
