package reviewprovider

// CodeRabbit can revise its counted outside inventory in a second submitted
// review. The later form repeats the full metadata and every original outside
// finding, if the first had any. Only the later actionable count governs the original attached roots.
func splitSubmittedReviews(reviews []HostedReview, head string) ([]HostedReview, string, int, map[string]bool, map[string]bool, bool) {
	first, latest := reviews[0], reviews[1]
	if latest.SubmittedAt.Before(first.SubmittedAt) {
		first, latest = latest, first
	}
	if first.ID == latest.ID || !first.SubmittedAt.Before(latest.SubmittedAt) {
		return nil, "", 0, nil, nil, false
	}
	var firstScope, latestScope string
	run, firstCount, selected, firstValid := parseSubmittedReviewScope(first.Body, head, true, false, false, &firstScope)
	latestRun, count, _, latestValid := parseSubmittedReviewScope(latest.Body, head, true, false, false, &latestScope)
	if !firstValid || !latestValid {
		// Unknown layout: both parts must name the same run and file set.
		var latestSelected map[string]bool
		run, firstCount, selected, firstValid = parseSubmittedReviewLoose(first.Body, head)
		latestRun, count, latestSelected, latestValid = parseSubmittedReviewLoose(latest.Body, head)
		if !firstValid || !latestValid || len(selected) != len(latestSelected) {
			return nil, "", 0, nil, nil, false
		}
		for path := range selected {
			if !latestSelected[path] {
				return nil, "", 0, nil, nil, false
			}
		}
	} else if firstScope != latestScope {
		return nil, "", 0, nil, nil, false
	}
	if run != latestRun || firstCount == 0 || count == 0 {
		return nil, "", 0, nil, nil, false
	}
	old, okOld := splitSubmittedOutside(first, selected)
	current, okCurrent := splitSubmittedOutside(latest, selected)
	// The first review may have no outside section at all; the revision then
	// moves every outside finding into the later review.
	if !okOld || !okCurrent || len(old) >= len(current) {
		return nil, "", 0, nil, nil, false
	}
	repeated := make(map[string]bool, len(old))
	for fingerprint, previous := range old {
		if current[fingerprint] != previous {
			return nil, "", 0, nil, nil, false
		}
		repeated[fingerprint] = true
	}
	return []HostedReview{first, latest}, run, count, selected, repeated, true
}

func splitSubmittedOutside(review HostedReview, selected map[string]bool) (map[string]string, bool) {
	inventory := HostedFindingInventory{Complete: true}
	outside := map[string]string{}
	decoder := findingDecoder{inventory: &inventory, seen: map[string]bool{}, outsideSource: outside}
	decoder.summary(review, true)
	for _, finding := range inventory.Findings {
		if finding.Kind != "outside_diff" || !selected[finding.Path] {
			return nil, false
		}
	}
	return outside, inventory.Complete && len(outside) == len(inventory.Findings)
}

func splitSubmittedInlineCount(roots []ReviewComment, count int) bool {
	inventory := HostedFindingInventory{Complete: true}
	decoder := findingDecoder{inventory: &inventory, seen: map[string]bool{}}
	for _, root := range roots {
		decoder.inline(root)
	}
	return inventory.Complete && (count < 0 || len(inventory.Findings) == count)
}
