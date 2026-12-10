package client

import "testing"

func TestHostWakeAttentionAcceptsPopulatedServerWire(t *testing.T) {
	var page HostWakeAttentionPage
	body := []byte(`{"items":[{"worker_id":"scout","kind":"codex","target":"thread","claim_generation":100,"sequence":101,"event_type":"message.sent"}],"next_cursor":"opaque","has_more":false}`)
	if err := decodeResponse(body, &page); err != nil {
		t.Fatalf("cannot decode populated host attention: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].WorkerID != "scout" ||
		page.Items[0].ClaimGeneration != 100 || page.Items[0].Sequence != 101 {
		t.Fatalf("unexpected populated host attention page: %+v", page)
	}
}
