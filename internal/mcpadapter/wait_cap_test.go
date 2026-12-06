package mcpadapter

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPWaitCapShortensAndExplains(t *testing.T) {
	for raw, want := range map[string]int{`{"cursor":"c","wait_seconds":900}`: 900, `{"wait_seconds":181}`: 181, `{"wait_seconds":180}`: 0, `{"wait_seconds":901}`: 0, `{"wait_seconds":"x"}`: 0, `{}`: 0} {
		out, requested := capToolWait(json.RawMessage(raw))
		if requested != want {
			t.Fatal("cap decision", raw, requested)
		}
		var fields map[string]any
		_ = json.Unmarshal(out, &fields)
		if want > 0 && (fields["wait_seconds"] != float64(mcpWaitCeilingSeconds) || raw == `{"cursor":"c","wait_seconds":900}` && fields["cursor"] != "c") {
			t.Fatal("capped arguments", string(out))
		}
		if want == 0 && string(out) != raw {
			t.Fatal("uncapped arguments changed", string(out))
		}
	}
	noted := noteWaitCap(result(map[string]any{"timed_out": true}, false), 900)
	fields := noted.StructuredContent.(map[string]any)
	capped, _ := fields["wait_capped"].(map[string]any)
	if fields["timed_out"] != true || capped["requested_seconds"] != 900 || capped["applied_seconds"] != mcpWaitCeilingSeconds || capped["next_action"] == "" {
		t.Fatal("capped result lacks its note", fields)
	}
	failure := resultFailure(invalidArguments())
	if noteWaitCap(failure, 900) != failure || noteWaitCap(nil, 900) != nil {
		t.Fatal("errors must stay unchanged")
	}
	_ = (*mcp.CallToolResult)(noted)
}
