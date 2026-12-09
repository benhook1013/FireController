package coordimportmodel

import (
	"strings"
	"time"
)

// ParseRetainedMessageTime validates the stored wire spelling without narrowing
// legacy RFC3339 forms or mistaking a positive sub-nanosecond instant for zero.
func ParseRetainedMessageTime(value string) (time.Time, bool) {
	if len(value) > 64 {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, value)
	return at, err == nil && (!at.IsZero() || retainedMessageFraction(value) != "")
}

// retainedMessageFraction retains digits beyond Go's nanosecond precision.
func retainedMessageFraction(raw string) string {
	i := strings.IndexAny(raw, ".,")
	if i < 0 {
		return ""
	}
	end := i + 1
	for end < len(raw) && raw[end] >= '0' && raw[end] <= '9' {
		end++
	}
	return strings.TrimRight(raw[i+1:end], "0")
}

// time.Parse retains only nanoseconds. A tie still needs the full fraction of
// the original spelling, compared as digits with insignificant zeroes removed.
// RetainedMessageBefore compares two times from ParseRetainedMessageTime.
func RetainedMessageBefore(a time.Time, rawA string, b time.Time, rawB string) bool {
	if !a.Equal(b) {
		return a.Before(b)
	}
	return retainedMessageFraction(rawA) < retainedMessageFraction(rawB)
}
