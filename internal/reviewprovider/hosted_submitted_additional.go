package reviewprovider

import (
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// The observed markerless additional-only submission has one counted category,
// followed immediately by the existing h6-wrapped Review info. This recognizes
// its envelope only; it never supplies an inferred actionable count or inventory.
func (p *submittedReviewParser) additionalOnly() bool {
	line, ok := p.next()
	if !ok || line.hidden || line.quote != 0 || line.text != "<details>" {
		return false
	}
	start := p.at
	end, complete := findingBlock(p.lines, start, 0)
	if !complete {
		return false
	}
	p.at++
	header, ok := p.text()
	match := findingAdditionalHeader.FindStringSubmatch(header)
	if !ok || match == nil {
		return false
	}
	count, err := strconv.Atoi(match[1])
	if err != nil || count < 1 || count > 200 {
		return false
	}
	p.at = end + 1
	return true
}

// Complete provider collections independently prove the absence of attached or
// in-window orphan roots before this check. The positive counted category must
// decode in full, and every additional finding must name a selected file. These
// are unverified additional findings, never a fabricated clean/zero result.
func submittedAdditionalInventory(review HostedReview, selected map[string]bool) bool {
	lines, sound := findingLines(review.Body)
	if !sound {
		return false
	}
	// Category bodies are HTML blockquotes, not quoted examples. Do not let
	// their visible count claims disappear behind publication metadata scopes.
	// A soft-wrapped Markdown paragraph is one rendered sentence, so check each
	// visible line and each visible paragraph through refusal-only projections.
	var paragraph strings.Builder
	for _, line := range lines {
		if !line.hidden && strings.TrimSpace(line.text) == "" {
			if hasSubmittedActionableClaim(paragraph.String()) {
				return false
			}
			paragraph.Reset()
			continue
		}
		if line.countText == "" {
			continue
		}
		if hasSubmittedActionableClaim(line.countText) || hasBareSubmittedActionableLabel(line.countText) {
			return false
		}
		paragraph.WriteString(line.countText)
		paragraph.WriteByte('\n')
	}
	if hasSubmittedActionableClaim(paragraph.String()) {
		return false
	}
	inventory := HostedFindingInventory{Complete: true, Findings: []HostedFinding{}}
	decoder := findingDecoder{inventory: &inventory, seen: map[string]bool{}}
	decoder.summary(review, true)
	if !inventory.Complete || len(inventory.Findings) == 0 {
		return false
	}
	for _, finding := range inventory.Findings {
		if finding.Kind != "additional" || !selected[finding.Path] {
			return false
		}
	}
	return true
}

// A count declaration has a label separator (including malformed values) or a
// numeric value without its separator. Mentioning the phrase in ordinary
// finding prose is not a declaration.
var submittedActionableClaim = regexp.MustCompile(`(?i)\bactionable[ \t]+comments[ \t]+posted(?:[ \t]*:|[ \t]+[0-9]+\b)`)

// Attribute quotes can contain > without closing the tag. This is only a
// conservative count-refusal projection, not a general HTML inventory parser.
var submittedCountDecoration = regexp.MustCompile(`(?s)</?[A-Za-z](?:[^<>"']|"[^"]*"|'[^']*')*>`)
var submittedCountComment = regexp.MustCompile(`(?s)<!--.*?-->`)
var submittedCountTagName = regexp.MustCompile(`^</?([A-Za-z][A-Za-z0-9-]*)`)

// A formatted label without a value belongs to the line-level grammar only.
// The same formatted phrase inside a normal sentence is not metadata.
var bareSubmittedActionableLabel = regexp.MustCompile(`(?i)^\s*(?:(?:[-+*]|#{1,6})\s+)?(?:\*\*\s*actionable\s+comments\s+posted\s*\*\*|__\s*actionable\s+comments\s+posted\s*__)\s*$`)

func hasBareSubmittedActionableLabel(line string) bool {
	return bareSubmittedActionableLabel.MatchString(submittedRenderedCountText(line))
}

// HTML layout breaks separate words, while inline style tags do not.
func submittedRenderedCountText(text string) string {
	text = submittedCountComment.ReplaceAllString(text, "")
	return html.UnescapeString(submittedCountDecoration.ReplaceAllStringFunc(text, func(tag string) string {
		match := submittedCountTagName.FindStringSubmatch(tag)
		if match != nil {
			switch strings.ToLower(match[1]) {
			case "br", "p", "div", "li", "ul", "ol", "hr", "section", "blockquote", "h1", "h2", "h3", "h4", "h5", "h6", "pre", "tr", "td", "th":
				return " "
			}
		}
		return ""
	}))
}

// Inline Markdown link destinations do not contribute rendered count text.
var submittedCountMarkdownLink = regexp.MustCompile(`\[([^\]\r\n]+)\]\((?:[^()\r\n]|\([^()\r\n]*\))*\)`)
var submittedCountMarkdownReference = regexp.MustCompile(`\[([^\]\r\n]+)\]\[[^\]\r\n]*\]`)

func submittedCountWhitespace(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, text)
}

// Unescape only a punctuation escape consumed by Markdown. A pair of
// backslashes is one literal backslash, not a second escape introducer.
func normalizeSubmittedEscapedColon(text string) string {
	var result strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] == '\\' && i+1 < len(text) && (text[i+1] == ':' || text[i+1] == '\\') {
			i++
		}
		result.WriteByte(text[i])
	}
	return result.String()
}

// Decoration removal is a refusal-only view: it cannot supply structural
// markers, inventory or source offsets. Keep the raw check as well so decorated
// examples cannot erase an already visible contradictory declaration.
func hasSubmittedActionableClaim(text string) bool {
	uncommented := submittedCountComment.ReplaceAllString(text, "")
	for _, visible := range []string{text, uncommented,
		html.UnescapeString(submittedCountDecoration.ReplaceAllString(uncommented, "")),
		html.UnescapeString(submittedCountDecoration.ReplaceAllString(uncommented, " ")),
		submittedRenderedCountText(text),
	} {
		visible = submittedCountMarkdownLink.ReplaceAllString(visible, "${1}")
		for _, projected := range []string{visible, submittedCountMarkdownReference.ReplaceAllString(visible, "${1}")} {
			projected = submittedCountWhitespace(normalizeSubmittedEscapedColon(projected))
			if submittedActionableClaim.MatchString(projected) || submittedActionableClaim.MatchString(
				strings.NewReplacer("*", "", "_", "", "~", "", "`", "").Replace(projected)) {
				return true
			}
		}
	}
	return false
}
