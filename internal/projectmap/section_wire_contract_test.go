package projectmap_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/benhook1013/FireController/internal/projectmap"
)

func TestMapSectionReadOrderAndEmptyLinksWire(t *testing.T) {
	f := setup(t)
	var ids []string
	for _, key := range []string{"unlinked-one", "unlinked-two", "unlinked-three"} {
		w := f.raw(http.MethodPost, f.base(), f.token, key, []byte(`{"kind":"section","title":"Unlinked section"}`))
		expect(t, w, 201)
		var receipt projectmap.Receipt
		decode(t, w, &receipt)
		ids = append(ids, receipt.ID)
	}
	slices.Sort(ids)
	// Sorted IDs are 0, 1, 2; titles sort 1, 2, 0; positions sort 2, 0, 1.
	expect(t, f.replace(ids[0], "put-zulu", 1, projectmap.Editable{Kind: "section", Title: "Zulu", Position: 20}), 200)
	expect(t, f.replace(ids[1], "put-alpha", 1, projectmap.Editable{Kind: "section", Title: "Alpha", Position: 30}), 200)
	expect(t, f.replace(ids[2], "put-middle", 1, projectmap.Editable{Kind: "section", Title: "Middle", Position: 10}), 200)

	list := f.base() + "?kind=section&limit=1"
	var cursor string
	for i, id := range ids {
		path := list
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		w := f.call(http.MethodGet, path, f.reader, "", nil)
		expect(t, w, 200)
		var page projectmap.Page[projectmap.Summary]
		decode(t, w, &page)
		more := i+1 < len(ids)
		if len(page.Items) != 1 || page.Items[0].ID != id || page.HasMore != more || (page.Cursor != "") != more {
			t.Fatalf("default section page %d must follow ID, not title or position: %+v", i+1, page)
		}
		cursor = page.Cursor
	}

	type wireEntry struct {
		ID    string          `json:"id"`
		Links json.RawMessage `json:"links"`
	}
	w := f.call(http.MethodGet, f.base()+"/"+ids[0], f.reader, "", nil)
	expect(t, w, 200)
	var detail wireEntry
	decode(t, w, &detail)
	if detail.ID != ids[0] || string(detail.Links) != "[]" {
		t.Fatalf("unlinked section detail must encode links as []: %s", w.Body.String())
	}

	w = f.call(http.MethodGet, "/api/v1/projects/"+f.project+"/map/editorial", f.reader, "", nil)
	expect(t, w, 200)
	var editorial projectmap.Page[wireEntry]
	decode(t, w, &editorial)
	if len(editorial.Items) != 3 || editorial.Items[0].ID != ids[2] || editorial.Items[1].ID != ids[0] || editorial.Items[2].ID != ids[1] {
		t.Fatalf("editorial order must use position rather than ID or title: %+v", editorial)
	}
	for _, item := range editorial.Items {
		if string(item.Links) != "[]" {
			t.Fatalf("unlinked editorial section must encode links as []: %s", w.Body.String())
		}
	}
}
