package reviewprovider

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

var findingMarkerText = regexp.MustCompile(`<!-- cr-comment:v1:[a-f0-9]{24} -->`)

// A real review whose summary disagrees with its attached roots imports the
// findings it can read with a coverage limit, instead of failing the import.
// Attribution and an empty (clean) inventory stay strict.
func TestHostedLenientImportWarnsInsteadOfFailing(t *testing.T) {
	raw, err := os.ReadFile("testdata/coderabbit-hosted-late-stamped-roots.json")
	if err != nil {
		t.Fatal(err)
	}
	var c realHostedCapture
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	decode := func(s HostedPublicationSnapshot) (HostedFindingInventory, HostedFindingInventory) {
		strict, err := ExtractHostedFindings(s, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
		if err != nil {
			t.Fatal(err)
		}
		lenient, err := ExtractHostedFindingsLenient(s, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
		if err != nil {
			t.Fatal(err)
		}
		return strict, lenient
	}
	with := func(change func(*HostedPublicationSnapshot)) HostedPublicationSnapshot {
		s := c.Snapshot
		s.ReviewComments = append([]ReviewComment(nil), c.Snapshot.ReviewComments...)
		s.Reviews = append([]HostedReview(nil), c.Snapshot.Reviews...)
		change(&s)
		return s
	}

	unreadable := with(func(s *HostedPublicationSnapshot) {
		s.ReviewComments[0].Body = findingMarkerText.ReplaceAllString(s.ReviewComments[0].Body, "")
	})
	strict, lenient := decode(unreadable)
	if strict.Complete {
		t.Fatal("strict decode accepted an unreadable root")
	}
	if !lenient.Complete || len(lenient.Findings) != 26 || len(lenient.CoverageLimits) == 0 || !strings.Contains(strings.Join(lenient.CoverageLimits, " "), "Check the PR on GitHub") {
		t.Fatalf("lenient: complete=%v reason=%s/%s findings=%d limits=%q", lenient.Complete, lenient.Reason, lenient.Publication.Reason, len(lenient.Findings), lenient.CoverageLimits)
	}

	_, lenient = decode(c.Snapshot)
	if !lenient.Complete || len(lenient.Findings) != 27 || len(lenient.CoverageLimits) != 0 {
		t.Fatalf("agreeing review: complete=%v findings=%d limits=%q", lenient.Complete, len(lenient.Findings), lenient.CoverageLimits)
	}

	for name, change := range map[string]func(*HostedPublicationSnapshot){
		"no roots is a clean claim": func(s *HostedPublicationSnapshot) { s.ReviewComments = []ReviewComment{} },
		"foreign root actor":        func(s *HostedPublicationSnapshot) { s.ReviewComments[0].Author.ID++ },
		"root on another head":      func(s *HostedPublicationSnapshot) { s.ReviewComments[0].OriginalHeadSHA = strings.Repeat("b", 40) },
	} {
		if _, lenient := decode(with(change)); lenient.Complete {
			t.Fatalf("%s: lenient import accepted it (%d findings)", name, len(lenient.Findings))
		}
	}
}

// A stated inline count that disagrees with the attached roots becomes a
// coverage limit; the attached roots import.
func TestHostedLenientImportWarnsOnRootCountMismatch(t *testing.T) {
	c := loadRealHostedCaptures(t)[0] // marked, "posted (5)"
	s := c.Snapshot
	s.Reviews = append([]HostedReview(nil), c.Snapshot.Reviews...)
	for i := range s.Reviews {
		s.Reviews[i].Body = strings.Replace(s.Reviews[i].Body, "posted (5)", "posted (6)", 1)
	}
	strict, err := ExtractHostedFindings(s, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
	if err != nil || strict.Complete || strict.Publication.Reason != "root_count_mismatch" {
		t.Fatalf("strict: complete=%v reason=%s err=%v", strict.Complete, strict.Publication.Reason, err)
	}
	lenient, err := ExtractHostedFindingsLenient(s, c.Intent, c.PostingActor, c.ProviderActor, c.EarliestPosting)
	if err != nil || !lenient.Complete || len(lenient.Findings) != 7 || !strings.Contains(strings.Join(lenient.CoverageLimits, " "), "counted 6 inline findings but 5") {
		t.Fatalf("lenient: complete=%v reason=%s findings=%d limits=%q err=%v", lenient.Complete, lenient.Reason, len(lenient.Findings), lenient.CoverageLimits, err)
	}
}
