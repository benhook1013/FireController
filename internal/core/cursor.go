package core

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
)

const maxCursorBytes = 4096

type cursorValue struct{ Instance, Principal, Project, Filter, After string }

func (s *Store) Cursor(scope Scope, filter, after string) string {
	data, _ := json.Marshal(cursorValue{s.instanceID, scope.PrincipalID, scope.ProjectID, filter, after})
	mac := hmac.New(sha256.New, s.signingKey)
	_, _ = mac.Write(data)
	return base64.RawURLEncoding.EncodeToString(data) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// CursorMismatch returns the same error for malformed or out-of-scope cursors.
func CursorMismatch() error {
	return Fail("validation_failed", "The cursor does not match this instance, principal, project and filter.", 400)
}

func (s *Store) ParseCursor(scope Scope, filter, cursor string) (string, error) {
	_, after, err := s.ParseCursorMatching(scope, cursor, func(candidate string) bool {
		return candidate == filter
	})
	return after, err
}

// ParseDeliveryWorkerCursor leaves room for a bounded opaque retained worker
// ID in the position. Other cursor families keep their original wire limit.
func (s *Store) ParseDeliveryWorkerCursor(scope Scope, filter, cursor string) (string, error) {
	limit := maxCursorBytes + (MaxEventPayloadBytes*4+2)/3
	_, after, err := s.parseCursorMatching(scope, cursor, limit, func(candidate string) bool {
		return candidate == filter
	})
	return after, err
}

// ParseCursorMatching verifies the signature and scope before calling matches.
// It lets endpoints reject malformed cursors before reading filter-dependent state.
// An endpoint with state-dependent filtering must also match that exact filter.
func (s *Store) ParseCursorMatching(scope Scope, cursor string, matches func(filter string) bool) (filter, after string, err error) {
	return s.parseCursorMatching(scope, cursor, maxCursorBytes, matches)
}

// ParseExtendedFilterCursor accepts a bounded expansion of the base filter
// without enlarging the cursor budget for the same base-filter cursor.
func (s *Store) ParseExtendedFilterCursor(scope Scope, cursor, baseFilter string, extendedFilterBytes int, matches func(filter string) bool) (filter, after string, err error) {
	if matches == nil || extendedFilterBytes < 0 || extendedFilterBytes > 128 {
		return "", "", CursorMismatch()
	}
	wireLimit := func(filterGrowth int) int {
		// Round up: the Base64 size difference also depends on alignment.
		return maxCursorBytes + (max(0, filterGrowth)*4+2)/3
	}
	return s.parseCursorMatching(scope, cursor, wireLimit(extendedFilterBytes), func(filter string) bool {
		// Callers supply exact ASCII filter syntax before using this allowance.
		growth := len(filter) - len(baseFilter)
		return growth <= extendedFilterBytes && matches(filter) && len(cursor) <= wireLimit(growth)
	})
}

func (s *Store) parseCursorMatching(scope Scope, cursor string, maxBytes int, matches func(filter string) bool) (filter, after string, err error) {
	if cursor == "" {
		return "", "", nil
	}
	invalid := CursorMismatch()
	if matches == nil || len(cursor) > maxBytes {
		return "", "", invalid
	}
	parts := strings.Split(cursor, ".")
	if len(parts) != 2 {
		return "", "", invalid
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", "", invalid
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", invalid
	}
	mac := hmac.New(sha256.New, s.signingKey)
	_, _ = mac.Write(data)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return "", "", invalid
	}
	var value cursorValue
	if json.Unmarshal(data, &value) != nil || value.Instance != s.instanceID || value.Principal != scope.PrincipalID || value.Project != scope.ProjectID || !matches(value.Filter) {
		return "", "", invalid
	}
	return value.Filter, value.After, nil
}
