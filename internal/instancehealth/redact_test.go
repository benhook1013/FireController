package instancehealth

import (
	"strings"
	"testing"
)

func TestRedactKeepsErrorCodesAndDropsTokens(t *testing.T) {
	got := redact("review_operations_list failed: automation_authorization_changed then ghp_AbCdEf0123456789AbCdEf0123 at https://x.example/a")
	for _, keep := range []string{"review_operations_list", "automation_authorization_changed"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("redact dropped %q: %q", keep, got)
		}
	}
	if strings.Contains(got, "ghp_") || strings.Contains(got, "https://") {
		t.Fatalf("redact kept a secret-like value: %q", got)
	}
}
