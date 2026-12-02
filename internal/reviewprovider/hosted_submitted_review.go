package reviewprovider

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// HostedSubmittedReview binds a positive submitted review to its real provider
// run and finished-command reply without inventing publication/attempt IDs.
type HostedSubmittedReview struct {
	ProviderRunID   string
	Acknowledgement IssueComment
	repeatedOutside map[string]bool
}

var submittedIgnored = regexp.MustCompile(`^<summary>(?:⛔|` + standingPicture + `) Files ignored due to path filters: (0|[1-9][0-9]{0,4})</summary>$`)
var submittedSelected = regexp.MustCompile(`^<summary>(?:📒|` + standingPicture + `) Files selected for processing: (0|[1-9][0-9]{0,4})</summary>$`)
var submittedNoReviewable = regexp.MustCompile(`^<summary>(?:💤|` + standingPicture + `) Files with no reviewable changes: (0|[1-9][0-9]{0,4})</summary>$`)
var submittedAutofix = regexp.MustCompile(`^- \[ \] <!-- \{"checkboxId":"` + publicationUUID + `"\} --> (.+)$`)
var submittedDecorated = map[string]*regexp.Regexp{
	"ℹ️ Review info":       findingReviewInfoIcon,
	"⚙️ Run configuration": regexp.MustCompile(`^<summary>` + standingPicture + ` Run configuration</summary>$`),
	"📥 Commits":            regexp.MustCompile(`^<summary>` + standingPicture + ` Commits</summary>$`),
}

// Only the observed submitted-review envelope is recognized. In particular,
// prompt text and examples cannot supply any inventory or run metadata.
type submittedReviewParser struct {
	lines []findingLine
	at    int
}

func (p *submittedReviewParser) next() (findingLine, bool) {
	for p.at < len(p.lines) && p.lines[p.at].text == "" {
		p.at++
	}
	if p.at == len(p.lines) {
		return findingLine{}, false
	}
	return p.lines[p.at], true
}
func (p *submittedReviewParser) take(want string, hidden bool) bool {
	line, ok := p.next()
	if !ok || line.quote != 0 || line.hidden != hidden || line.text != want {
		return false
	}
	p.at++
	return true
}
func (p *submittedReviewParser) text() (string, bool) {
	line, ok := p.next()
	if !ok || line.quote != 0 || line.hidden {
		return "", false
	}
	p.at++
	return line.text, true
}
func (p *submittedReviewParser) block(label string) bool {
	if !p.take("<details>", false) {
		return false
	}
	line, ok := p.next()
	if !ok || line.quote != 0 || line.hidden || line.text != "<summary>"+label+"</summary>" && (submittedDecorated[label] == nil || !submittedDecorated[label].MatchString(line.text)) {
		return false
	}
	p.at++
	return true
}

// Only the observed optional dl/dd wrapper is accepted, with a matching close.
func (p *submittedReviewParser) wrap() (wrapped, ok bool) {
	if line, _ := p.next(); line.text == "<dl>" {
		if !p.take("<dl>", false) || !p.take("<dd>", false) {
			return true, false
		}
		p.take("<br>", false)
		return true, true
	}
	return false, true
}
func (p *submittedReviewParser) close(wrapped bool) bool {
	return (!wrapped || p.take("</dd>", false) && p.take("</dl>", false)) && p.take("</details>", false)
}

// The caution contains real counted outside findings. Validate it through the
// ordinary finding decoder; it is never discarded as presentation or metadata.
func (p *submittedReviewParser) caution(body string) bool {
	line, present := p.next()
	if !present || line.quote != 1 || line.text != "[!CAUTION]" {
		return true
	}
	if line.hidden {
		return false
	}
	p.at++
	line, ok := p.next()
	if !ok || line.hidden || line.quote != 1 || line.text != "Some comments are outside the diff and can’t be posted inline due to GitHub limitations." {
		return false
	}
	p.at++
	line, ok = p.next()
	if !ok || line.hidden || line.quote != 1 || !findingOutsideHeader.MatchString(line.text) {
		return false
	}
	inventory := HostedFindingInventory{Complete: true, Findings: []HostedFinding{}}
	decoder := findingDecoder{inventory: &inventory, seen: map[string]bool{}}
	p.at = decoder.outside(body, p.lines, p.at, 0) + 1
	return inventory.Complete
}

// filePaths consumes the counted file list after its details heading.
func (p *submittedReviewParser) filePaths(count int, entry *regexp.Regexp) (map[string]bool, bool) {
	wrapped, valid := p.wrap()
	if !valid || count < 0 || count > 10000 {
		return nil, false
	}
	paths := map[string]bool{}
	for {
		if line, _ := p.next(); line.text == "</details>" || wrapped && line.text == "</dd>" {
			break
		}
		line, valid := p.text()
		if !valid {
			return nil, false
		}
		path := entry.FindStringSubmatch(line)
		if path == nil || !validRepoPath(path[1]) || paths[path[1]] || len(paths) >= count {
			return nil, false
		}
		paths[path[1]] = true
	}
	return paths, len(paths) == count && p.close(wrapped)
}

func legacySubmittedPrompt(lines []findingLine, start int) (int, bool) {
	end, complete := findingBlock(lines, start, 0)
	label := submittedReviewParser{lines: lines, at: start + 1}
	header, visible := label.text()
	return end, complete && visible && (header == "<summary>🤖 Prompt to fix review comments</summary>" || findingPromptIcon.MatchString(header))
}

func (p *submittedReviewParser) submittedMinor(body string) ([]HostedFinding, bool) {
	start := p.at
	if !p.take("<details>", false) {
		return nil, false
	}
	header, ok := p.text()
	if !ok || !findingMinorHeader.MatchString(header) {
		return nil, false
	}
	end, closed := findingBlock(p.lines, start, 0)
	if !closed {
		return nil, false
	}
	lines, valid := findingAdditionalLayout(p.lines, start, end)
	if !valid {
		return nil, false
	}
	inv := HostedFindingInventory{Complete: true}
	d := findingDecoder{inventory: &inv, seen: map[string]bool{}}
	d.groupedSummary(body, lines, start, end, 1, "minor", findingMinorHeader)
	p.at = end + 1
	return inv.Findings, inv.Complete && len(inv.Findings) > 0
}

func parseSubmittedReview(body, head string) (run string, count int, selected map[string]bool, ok bool) {
	return parseSubmittedReviewEnvelope(body, head, false, false)
}

func parseSubmittedReviewEnvelope(body, head string, current, marked bool) (run string, count int, selected map[string]bool, ok bool) {
	return parseSubmittedReviewKind(body, head, current, marked, false)
}

func parseSubmittedReviewKind(body, head string, current, marked, additionalOnly bool) (run string, count int, selected map[string]bool, ok bool) {
	return parseSubmittedReviewScope(body, head, current, marked, additionalOnly, nil)
}

func parseSubmittedReviewScope(body, head string, current, marked, additionalOnly bool, scope *string) (run string, count int, selected map[string]bool, ok bool) {
	if !validBody(body) {
		return
	}
	lines, sound := findingLines(body)
	if !sound {
		return
	}
	p := submittedReviewParser{lines: lines}
	var minor []HostedFinding
	if !p.take("<!-- coderabbit-ai-generated:v1 -->", true) {
		return
	}
	if additionalOnly {
		if !current || marked || !p.additionalOnly() || !p.take("<h6>", false) {
			return
		}
	} else {
		if line, _ := p.next(); !current || line.text != "---" {
			claim, valid := p.text()
			match := publicationActionable.FindStringSubmatch(claim)
			if !valid || match == nil {
				return
			}
			count = publicationActionableCount(match)
			if count < 1 || count > 200 || !p.caution(body) {
				return
			}
		}
		if line, _ := p.next(); current && count > 0 && line.text == "<details>" {
			var valid bool
			minor, valid = p.submittedMinor(body)
			if !valid {
				return
			}
		}
		if !p.take("---", false) {
			return
		}
		if line, _ := p.next(); line.text == "<!-- autofix_checkbox_start -->" {
			if count == 0 || !p.take(line.text, true) {
				return
			}
			checkbox, found := p.next()
			match := submittedAutofix.FindStringSubmatch(checkbox.text)
			if !found || checkbox.quote != 0 || !checkbox.hidden || match == nil || !hostedPresentationCaption(match[1]) {
				return
			}
			p.at++
			if !p.take("<!-- autofix_checkbox_end -->", true) {
				return
			}
		}
		// The optional prompt is opaque. findingBlock retains visibility across
		// fences/quotes, so examples cannot close the prompt and become metadata.
		if current {
			if !p.fencedPrompt(body, false) || !p.take("<h6>", false) {
				return
			}
		} else if line, found := p.next(); found && !line.hidden && line.quote == 0 && line.text == "<details>" {
			prompt := p
			if prompt.fencedPrompt(body, false) {
				p = prompt
				if !p.take("---", false) {
					return
				}
			} else if end, legacy := legacySubmittedPrompt(lines, p.at); legacy {
				p.at = end + 1
				if !p.take("---", false) {
					return
				}
			}
		}
	}
	if scope != nil {
		line, found := p.next()
		if !found {
			return
		}
		*scope = body[line.start:]
	}
	if !p.block("ℹ️ Review info") {
		return
	}
	infoWrapped, valid := p.wrap()
	if !valid || !p.block("⚙️ Run configuration") {
		return
	}
	configWrapped, valid := p.wrap()
	if !valid {
		return
	}
	prefixes := []string{"- **Configuration used**: ", "- **Review profile**: ", "- **Plan**: "}
	if line, _ := p.next(); strings.HasPrefix(line.text, "- **Source mode**: ") {
		if !p.take("- **Source mode**: Auto", false) {
			return
		}
		prefixes = []string{"- **Repository**: ", "- **Branch**: ", "- **File**: ", "- **Commit**: ", "- **Layers**: ", "- **Review profile**: ", "- **Plan**: "}
	}
	for _, prefix := range prefixes {
		line, valid := p.text()
		value, found := strings.CutPrefix(line, prefix)
		if !valid || !found || !validPlainText(value, 1000) || strings.TrimSpace(value) == "" {
			return
		}
		if prefix == "- **Commit**: " || prefix == "- **File**: " {
			kind := "commit"
			if prefix == "- **File**: " {
				kind = "blob"
			}
			if selectedHead, proven := standingConfigurationHead(value, kind); !proven || selectedHead != head {
				return
			}
		}
	}
	line, valid := p.text()
	uuid := standingRunID.FindStringSubmatch(line)
	if !valid || uuid == nil {
		return
	}
	run = uuid[1]
	if !p.close(configWrapped) || !p.block("📥 Commits") {
		return
	}
	commitsWrapped, valid := p.wrap()
	if !valid {
		return
	}
	line, valid = p.text()
	comparison := hostedComparisonLine.FindStringSubmatch(line)
	if !valid || comparison == nil || strings.Trim(comparison[2], "`") != head || !p.close(commitsWrapped) || !p.take("<details>", false) {
		return
	}
	line, valid = p.text()
	if !valid {
		return
	}
	var ignored map[string]bool
	if match := submittedIgnored.FindStringSubmatch(line); match != nil {
		total, _ := strconv.Atoi(match[1])
		ignored, valid = p.filePaths(total, standingIgnoredFile)
		if !valid || !p.take("<details>", false) {
			return
		}
		line, valid = p.text()
	}
	files := submittedSelected.FindStringSubmatch(line)
	if !valid || files == nil {
		return
	}
	total, _ := strconv.Atoi(files[1])
	selected, valid = p.filePaths(total, standingFile)
	if !valid || total == 0 {
		return
	}
	for path := range selected {
		if ignored[path] {
			return
		}
	}
	for _, finding := range minor {
		if !selected[finding.Path] {
			return
		}
	}

	if line, _ := p.next(); line.text == "<details>" {
		if !p.take("<details>", false) {
			return
		}
		header, valid := p.text()
		match := submittedNoReviewable.FindStringSubmatch(header)
		if !valid || match == nil {
			return
		}
		expected, _ := strconv.Atoi(match[1])
		wrapped, sound := p.wrap()
		if !sound || !wrapped || expected > len(selected) {
			return
		}
		seen := map[string]bool{}
		for {
			if line, _ := p.next(); line.text == "</dd>" {
				break
			}
			text, valid := p.text()
			path, plain := strings.CutPrefix(text, "* ")
			if !valid || !plain || !validRepoPath(path) || strings.TrimSpace(path) != path || strings.ContainsAny(path, "`<>[]*") || !selected[path] || seen[path] || len(seen) >= expected {
				return
			}
			seen[path] = true
		}
		if len(seen) != expected || !p.close(true) {
			return
		}
	}
	if line, _ := p.next(); standingAvailability.MatchString(line.text) {
		if _, valid = p.text(); !valid {
			return
		}
	}
	if !p.close(infoWrapped) || current && !p.take("</h6>", false) || !p.take("<!-- This is an auto-generated comment by CodeRabbit for review status -->", true) {
		return
	}
	if marked {
		line, valid := p.text()
		if !valid || !publicationMarker.MatchString(line) {
			return
		}
	}
	_, extra := p.next()
	return run, count, selected, !extra
}

// An older review may use another envelope. Any visible Run ID claim outside
// known prompt/example scopes conservatively prevents reuse; this check only
// refuses attribution and never supplies positive run authority.
func submittedRunReused(body, run string) bool {
	lines, sound := findingLines(body)
	if !sound {
		return strings.Contains(body, run)
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if line.hidden || line.quote != 0 {
			continue
		}
		if line.text == "<details>" {
			end, valid := findingBlock(lines, i, 0)
			if !valid {
				return strings.Contains(body, run)
			}
			switch hostedComparisonLabel(nextFindingText(lines, i+1, end)) {
			case "prompt to fix review comments", "prompt for ai agents", "example":
				i = end
				continue
			}
		}
		if match := standingRunID.FindStringSubmatch(line.text); match != nil && match[1] == run {
			return true
		}
	}
	return false
}

func resolveSubmittedReview(snapshot HostedPublicationSnapshot, result HostedPublication, intent HostedTriggerIntent, provider Author, closing time.Time) (HostedPublication, bool) {
	return resolveSubmittedReviewBound(snapshot, result, intent, provider, closing, nil)
}

// A non-nil baseline permits only independently proven terminal publication
// settlement; ordinary extraction retains its submission-time edit boundary.
func resolveSubmittedReviewBound(snapshot HostedPublicationSnapshot, result HostedPublication, intent HostedTriggerIntent, provider Author, closing time.Time, baseline *HostedPublicationSnapshot) (HostedPublication, bool) {
	reviews := result.EligibleReviews
	if len(reviews) != 1 && len(reviews) != 2 {
		return result, false
	}
	var run string
	var count int
	var selected map[string]bool
	var repeatedOutside map[string]bool
	additionalOnly := false
	if len(reviews) == 2 {
		var valid bool
		reviews, run, count, selected, repeatedOutside, valid = splitSubmittedReviews(reviews, intent.HeadSHA)
		if !valid {
			return result, false
		}
	} else {
		var valid bool
		run, count, selected, valid = parseSubmittedReview(reviews[0].Body, intent.HeadSHA)
		if !valid {
			run, count, selected, valid = parseSubmittedReviewEnvelope(reviews[0].Body, intent.HeadSHA, true, false)
		}
		if !valid {
			run, count, selected, valid = parseSubmittedReviewKind(reviews[0].Body, intent.HeadSHA, true, false, true)
			additionalOnly = valid
		}
		if !valid {
			// Unknown layout: read the same facts structurally. A missing
			// count (-1) leaves the attached roots as the inventory.
			run, count, selected, valid = parseSubmittedReviewLoose(reviews[0].Body, intent.HeadSHA)
		}
		if !valid || count == 0 && !additionalOnly {
			return result, false
		}
	}
	review, latest := reviews[0], reviews[len(reviews)-1]
	inside := func(at time.Time) bool {
		return !at.Before(result.Trigger.CreatedAt) && (closing.IsZero() || at.Before(closing))
	}
	for _, other := range snapshot.Reviews {
		if !publicationActor(other.Author, provider) {
			continue
		}
		if other.State == "pending" || other.ID != review.ID && other.ID != latest.ID && (inside(other.SubmittedAt) || submittedRunReused(other.Body, run)) {
			return result, false
		}
	}
	var ack *IssueComment
	for _, comment := range snapshot.IssueComments {
		if !publicationActor(comment.Author, provider) {
			continue
		}
		// An immutable pre-trigger observation of a supported older result
		// proves reuse. The current standing copy may legitimately repeat the
		// submitted run after the trigger and is not rejected by this guard.
		if comment.UpdatedAt.Before(result.Trigger.CreatedAt) {
			if older, known := parseStandingZero(comment.Body); known && older.ProviderRunID == run {
				return result, false
			}
		}
		if !inside(comment.CreatedAt) && !inside(comment.UpdatedAt) {
			continue
		}
		if standingFinishedAck(comment.Body) {
			if ack != nil || !comment.CreatedAt.After(result.Trigger.CreatedAt) || !inside(comment.CreatedAt) || !inside(comment.UpdatedAt) || !comment.UpdatedAt.After(latest.SubmittedAt) {
				return result, false
			}
			copy := comment
			ack = &copy
		} else if inside(comment.CreatedAt) {
			return result, false
		}
	}
	if ack == nil {
		return result, false
	}
	if baseline != nil && !submittedSettlementBaseline(*baseline, result, reviews, *ack, provider, run) {
		return result, false
	}
	roots := []ReviewComment{}
	for _, comment := range snapshot.ReviewComments {
		if comment.InReplyToID != 0 {
			continue
		}
		if comment.ReviewID != review.ID {
			if latest.ID != review.ID && comment.ReviewID == latest.ID {
				return result, false
			}
			if publicationActor(comment.Author, provider) && (inside(comment.CreatedAt) || inside(comment.UpdatedAt)) {
				return result, false
			}
			continue
		}
		editBound := !comment.UpdatedAt.After(review.SubmittedAt)
		if baseline != nil {
			editBound = comment.UpdatedAt.Before(ack.UpdatedAt) && comment.CreatedAt.After(result.Trigger.CreatedAt)
			for _, old := range baseline.ReviewComments {
				if old.ID == comment.ID {
					editBound = false
				}
			}
		}
		if !publicationActor(comment.Author, provider) || comment.OriginalHeadSHA != intent.HeadSHA || !inside(comment.CreatedAt) || comment.CreatedAt.After(review.SubmittedAt) || !editBound || strings.TrimSpace(comment.Body) == "" || !selected[comment.Path] {
			return result, false
		}
		copy := comment
		copy.Line = copyPublicationLine(comment.Line)
		copy.StartLine = copyPublicationLine(comment.StartLine)
		copy.OriginalLine = copyPublicationLine(comment.OriginalLine)
		copy.OriginalStartLine = copyPublicationLine(comment.OriginalStartLine)
		roots = append(roots, copy)
	}
	if additionalOnly {
		if snapshot.ReviewComments == nil || len(roots) != 0 || !publicationCountAbsent(result) || !submittedAdditionalInventory(review, selected) {
			return result, false
		}
	} else if len(reviews) == 2 {
		if !splitSubmittedInlineCount(roots, count) {
			return result, false
		}
	} else if count >= 0 && !hostedInlineCountMatches(roots, count) {
		return result, false
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].ID < roots[j].ID })
	result.State, result.Reason = "attributed", "submitted_review_inventory_attributed"
	result.SubmittedReview = &HostedSubmittedReview{ProviderRunID: run, Acknowledgement: *ack, repeatedOutside: repeatedOutside}
	result.EligibleReviews = reviews
	result.Batches, result.Roots, result.FinishedAt = reviews, roots, ack.UpdatedAt
	return result, true
}
