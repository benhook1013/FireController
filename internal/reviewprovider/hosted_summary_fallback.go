package reviewprovider

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// The summary fallback reads a CodeRabbit review body whose layout the strict
// decoder does not know. It keeps only facts that survive layout changes:
//
//   - every cr-comment fingerprint marker outside code and quoted examples is
//     one finding, and it must have a file and line range;
//   - an unmarked "`first-last`:" item under a "path: N" file group is one
//     finding, fingerprinted by its content like the strict decoder does;
//   - a recognised category or file-group count must equal its items.
//
// Headings, badges and icons only hint at an item's kind, severity and file.
// Anything else (prose, banners, new blocks, reordering) is ignored. A marker
// it cannot place, or a recognised count that disagrees, fails the decode so
// the import blocks for attention instead of dropping a finding.

var fallbackMarker = regexp.MustCompile(`^<!-- cr-comment:v1:([a-f0-9]{24}) -->(?:</li>|</div>|</blockquote>|</details>|\s)*$`)
var fallbackStrong = regexp.MustCompile(`<strong>(.+?)</strong>`)
var fallbackTag = regexp.MustCompile(`<[^<>]*>`)
var fallbackHTMLLocation = regexp.MustCompile(`<code>([^<>\s]+)</code>,? lines? <code>([0-9]+)(?:\s*(?:-|–|to)\s*([0-9]+))?</code>`)
var fallbackTickLocation = regexp.MustCompile("`([^`\\s]+):([0-9]+)(?:-([0-9]+))?`")
var fallbackBadge = regexp.MustCompile(`alt="([A-Za-z ]+)"`)
var fallbackCounts = map[string]*regexp.Regexp{"outside_diff": findingOutsideHeader, "minor": findingMinorHeader, "additional": findingAdditionalHeader, "duplicate": findingDuplicateHeader}

type summaryFallback struct {
	d                       *findingDecoder
	review                  HostedReview
	lines                   []findingLine
	kind, severity, path    string
	group                   string // count key of the current file group
	declared, decoded       map[string]int
	previous, listed, block int // previous marker; this item's <li> and first <details>
	pending                 int // range line of an unmarked grouped item
}

func (d *findingDecoder) markedSummary(review HostedReview) {
	lines, _ := findingLines(review.Body)
	f := summaryFallback{d: d, review: review, lines: lines, kind: "additional", declared: map[string]int{}, decoded: map[string]int{}, previous: -1, listed: -1, block: -1, pending: -1}
	for i, l := range lines {
		if l.hidden {
			// A marker inside an HTML comment line is not an example: it is a
			// finding this reading cannot place, so it must not be dropped.
			if !l.code && strings.Contains(l.text, "cr-comment") {
				d.fail("finding_fingerprint_invalid")
			}
			continue
		}
		if strings.Contains(l.text, "cr-comment") {
			f.marker(i)
			continue
		}
		f.heading(i)
		switch {
		case strings.HasPrefix(l.text, "<li>") && f.listed < 0:
			f.listed = i
		case l.text == "<details>" && f.block < 0:
			f.block = i
		case f.path != "" && findingRange.MatchString(l.text):
			f.flush(i - 1)
			f.pending = i
		}
	}
	f.flush(len(lines) - 1)
	for key, n := range f.declared {
		if f.decoded[key] != n {
			d.fail("finding_count_mismatch")
		}
	}
}

// heading applies category, severity and file-group hints from one line.
func (f *summaryFallback) heading(i int) {
	text := f.lines[i].text
	for category, header := range fallbackCounts {
		if m := header.FindStringSubmatch(text); m != nil {
			n, _ := strconv.Atoi(m[1])
			f.declared[category] += n
		}
	}
	summary := strings.HasPrefix(text, "<summary>")
	if !summary && !strings.HasPrefix(text, "#") && !(strings.HasPrefix(text, "**") && strings.HasSuffix(text, "**")) {
		return
	}
	label := strings.ToLower(fallbackTag.ReplaceAllString(text, ""))
	kind := ""
	switch {
	case strings.Contains(label, "outside diff") || strings.Contains(text, `alt="Outside diff"`):
		kind = "outside_diff"
	case strings.Contains(label, "duplicate comments") || strings.Contains(text, `alt="Duplicate"`):
		kind = "duplicate"
	case strings.Contains(label, "minor comments"):
		kind = "minor"
	case strings.Contains(label, "additional comments"):
		kind = "additional"
	}
	if kind != "" {
		f.flush(i - 1)
		f.kind, f.severity, f.path, f.group = kind, "", "", ""
	}
	if !summary || kind != "" {
		return
	}
	if m := fallbackBadge.FindStringSubmatch(text); m != nil {
		if severity := findingSeverity(m[1]); severity != "" {
			f.severity = severity
			return
		}
	}
	path, count := "", ""
	if m := findingAdditionalGroup.FindStringSubmatch(text); m != nil {
		path, count = m[1], m[4]
	} else if m := findingMinorGroup.FindStringSubmatch(text); m != nil {
		path, count = m[1], m[2]
	}
	if path != "" && validRepoPath(path) {
		f.flush(i - 1)
		if f.group != "" && f.decoded[f.group] == 0 {
			// A group whose first content is another group was a wrapper
			// heading, not a file.
			delete(f.declared, f.group)
		}
		n, _ := strconv.Atoi(count)
		f.path, f.group = path, fmt.Sprintf("file %d", i)
		f.declared[f.group] += n
	}
}

func (f *summaryFallback) marker(i int) {
	l := f.lines[i]
	from := f.previous + 1
	if f.pending >= 0 {
		from = f.pending
	}
	f.previous = i
	listed, block, rangeLine := f.listed, f.block, f.pending
	f.listed, f.block, f.pending = -1, -1, -1
	m := fallbackMarker.FindStringSubmatch(l.text)
	if m == nil {
		f.d.fail("finding_fingerprint_invalid")
		return
	}
	if rangeLine < 0 {
		for j := from; j < i; j++ {
			if !f.lines[j].hidden && findingRange.MatchString(f.lines[j].text) {
				rangeLine = j
				break
			}
		}
	}
	// The item is its list entry, else everything after the previous marker
	// from its first block or its range line.
	first := from
	switch {
	case listed >= 0:
		first = listed
	case block >= 0 && (rangeLine < 0 || block < rangeLine):
		first = block
	case rangeLine >= 0:
		first = rangeLine
	}
	f.emit(first, i, rangeLine, m[1])
}

// flush closes an unmarked grouped item that ends at line last.
func (f *summaryFallback) flush(last int) {
	if f.pending < 0 {
		return
	}
	first := f.pending
	f.pending, f.listed, f.block = -1, -1, -1
	f.previous = last
	f.emit(first, last, first, "")
}

func (f *summaryFallback) emit(first, last, rangeLine int, fingerprint string) {
	body := f.review.Body
	for last > first && f.lines[last].text == "" {
		last--
	}
	start, end := f.lines[first].start, f.lines[last].end
	if end-start > 16<<10 {
		start = end - 16<<10
	}
	text := body[start:end]
	finding := HostedFinding{Kind: f.kind, ReviewID: f.review.ID, Severity: f.severity, Title: f.title(first, last)}
	loc := fallbackHTMLLocation.FindStringSubmatch(text)
	if loc == nil {
		loc = fallbackTickLocation.FindStringSubmatch(text)
	}
	if loc == nil && f.path != "" && rangeLine >= 0 {
		// Grouped items carry only "`first-last`: ..." under a file heading.
		r := findingRange.FindStringSubmatch(f.lines[rangeLine].text)
		loc = []string{"", f.path, r[1], r[2]}
		if severity := findingSeverity(strings.Trim(strings.SplitN(r[3], " · ", 2)[0], "*")); severity != "" {
			finding.Severity = severity
		}
	}
	if loc != nil {
		if path, err := url.PathUnescape(loc[1]); err == nil && validRepoPath(path) {
			if a, b, ok := findingLocation(loc[2], loc[3]); ok {
				finding.Path, finding.StartLine, finding.EndLine = path, a, b
			}
		}
	}
	if finding.Path == "" {
		f.d.fail("finding_location_invalid")
		return
	}
	if fingerprint == "" {
		digest := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s:%d:%d:%s", f.kind, f.review.ID, finding.Path, *finding.StartLine, *finding.EndLine, text)))
		fingerprint = hex.EncodeToString(digest[:12])
	}
	finding.Fingerprint = fingerprint
	if f.d.outsideSource != nil && f.kind == "outside_diff" {
		f.d.outsideSource[fingerprint] = text
	}
	f.decoded[f.kind]++
	if f.group != "" {
		f.decoded[f.group]++
	}
	f.d.record(body, start, end, finding)
}

// title is the item's first whole-line bold text, else its first <strong>.
func (f *summaryFallback) title(first, last int) string {
	for j := first; j <= last; j++ {
		if l := f.lines[j]; !l.hidden {
			if m := findingTitle.FindStringSubmatch(l.text); m != nil && findingSeverity(m[1]) == "" {
				return m[1]
			}
		}
	}
	for j := first; j <= last; j++ {
		if l := f.lines[j]; !l.hidden {
			if m := fallbackStrong.FindStringSubmatch(l.text); m != nil {
				if title := strings.TrimSpace(fallbackTag.ReplaceAllString(m[1], "")); title != "" && findingSeverity(title) == "" {
					return title
				}
			}
		}
	}
	return ""
}
