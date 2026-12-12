package reviewprovider

import (
	"html"
	"regexp"
	"strings"
	"unicode"
)

var hostedComparisonLine = regexp.MustCompile("^Reviewing files that changed from the base of the PR and between ([a-f0-9]{40}|`[a-f0-9]{40}`) and ([a-f0-9]{40}|`[a-f0-9]{40}`)\\.$")
var hostedComparisonTokens = regexp.MustCompile(`<!--|-->|<[^>]*>`)
var hostedComparisonTag = regexp.MustCompile(`(?i)^</?([a-z][a-z0-9-]*)(?:[ \t/>]|$)`)
var hostedComparisonDecoration = regexp.MustCompile(`<[^>]+>`)

func hostedComparisonLabel(summary string) string {
	label := html.UnescapeString(hostedComparisonDecoration.ReplaceAllString(summary, ""))
	label = strings.ToLower(strings.Join(strings.Fields(label), " "))
	return strings.TrimLeftFunc(label, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsSymbol(r) || r == 'ℹ' || r == '\ufe0f' || r == '\ufe0e'
	})
}

type hostedComparisonFrame struct {
	tag                string
	metadata, labelled bool
}

// One scanner owns both visibility and HTML scopes: removing blockquote lines
// before matching their details closers would corrupt the surrounding context.
type hostedComparisonScanner struct {
	visibilityOnly            bool
	frames                    []hostedComparisonFrame
	blocked                   int
	comment, summary          bool
	label                     strings.Builder
	fence                     byte
	fenceLength               int
	head, parent, merge, base string
}

func (s *hostedComparisonScanner) inPre() bool {
	return len(s.frames) > 0 && s.frames[len(s.frames)-1].tag == "pre"
}

func (s *hostedComparisonScanner) text(text, line string) bool {
	if s.comment || s.inPre() {
		return true
	}
	if s.summary {
		s.label.WriteString(text)
		return true
	}
	if s.visibilityOnly || s.blocked != 0 || !strings.Contains(strings.ToLower(text), "reviewing files") {
		return true
	}
	declaration := hostedComparisonLine.FindStringSubmatch(line)
	if declaration == nil {
		return false
	}
	start, end := strings.Trim(declaration[1], "`"), strings.Trim(declaration[2], "`")
	if end != s.head || start != s.parent && start != s.merge || s.base != "" && start != s.base {
		return false
	}
	s.base = start
	return true
}

func hostedComparisonVoid(tag string) bool {
	switch tag {
	case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr":
		return true
	}
	return false
}

func (s *hostedComparisonScanner) token(token string) bool {
	if s.inPre() {
		match := hostedComparisonTag.FindStringSubmatch(token)
		if match == nil || strings.ToLower(match[1]) != "pre" || !strings.HasPrefix(token, "</") {
			return true
		}
	}
	if s.comment {
		if token == "-->" {
			s.comment = false
		}
		return true
	}
	if token == "<!--" {
		s.comment = true
		return true
	}
	if token == "-->" {
		return false
	}
	match := hostedComparisonTag.FindStringSubmatch(token)
	if match == nil {
		return true
	}
	tag := strings.ToLower(match[1])
	closing := strings.HasPrefix(token, "</")
	if s.inPre() && !(tag == "pre" && closing) {
		return true
	}
	if s.summary {
		if tag == "summary" && closing {
			frame := &s.frames[len(s.frames)-1]
			label := hostedComparisonLabel(s.label.String())
			frame.metadata = label == "review info" || label == "commits"
			frame.labelled = true
			if frame.metadata {
				s.blocked--
			}
			s.summary = false
			s.label.Reset()
			return true
		}
		if tag == "details" || tag == "summary" || tag == "blockquote" || tag == "pre" {
			return false
		}
		s.label.WriteString(token)
		return true
	}
	if tag == "summary" {
		if closing || len(s.frames) == 0 || s.frames[len(s.frames)-1].tag != "details" || s.frames[len(s.frames)-1].labelled {
			return false
		}
		s.summary = true
		s.label.Reset()
		return true
	}
	if hostedComparisonVoid(tag) {
		return !closing
	}
	if closing {
		if len(s.frames) == 0 || s.frames[len(s.frames)-1].tag != tag {
			return false
		}
		if !s.frames[len(s.frames)-1].metadata {
			s.blocked--
		}
		s.frames = s.frames[:len(s.frames)-1]
		return true
	}
	if strings.HasSuffix(token, "/>") && tag != "details" && tag != "blockquote" && tag != "pre" {
		return true
	}
	// Observed definition lists only present an already recognized metadata
	// body. They cannot establish metadata or cross a blocked ancestor; their
	// ordinary matching closers still own and validate the scope stack.
	presentation := (tag == "dl" || tag == "dd") && s.blocked == 0 && len(s.frames) > 0 && s.frames[len(s.frames)-1].metadata
	s.frames = append(s.frames, hostedComparisonFrame{tag: tag, metadata: presentation})
	if !presentation {
		s.blocked++
	}
	return true
}

func (s *hostedComparisonScanner) body(body string) bool {
	open, close := currentReviewHeadingOffsets(body)
	position := 0
	for _, raw := range strings.Split(body, "\n") {
		wrapper := position == open || position == close
		position += len(raw) + 1
		if wrapper && len(s.frames) == 0 && s.fence == 0 && !s.comment && !s.summary {
			continue
		}
		line := strings.TrimSuffix(raw, "\r")
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)
		if s.fence != 0 {
			n := 0
			for n < len(trimmed) && trimmed[n] == s.fence {
				n++
			}
			if indent <= 3 && n >= s.fenceLength && strings.TrimSpace(trimmed[n:]) == "" {
				s.fence = 0
			}
			continue
		}
		if !s.comment && !s.inPre() && !s.summary {
			if indent > 3 || strings.HasPrefix(trimmed, "\t") || strings.HasPrefix(trimmed, ">") {
				continue
			}
			if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
				n := 0
				for n < len(trimmed) && trimmed[n] == trimmed[0] {
					n++
				}
				if n >= 3 {
					s.fence = trimmed[0]
					s.fenceLength = n
					continue
				}
			}
		}
		offset := 0
		spans := hostedComparisonTokens.FindAllStringIndex(line, -1)
		if s.visibilityOnly && !s.comment && !s.inPre() && !s.summary {
			var ok bool
			spans, ok = hostedVisiblePrefixTokens(line, spans, len(s.frames) != 0)
			if !ok {
				return false
			}
		}
		for _, span := range spans {
			if !s.text(line[offset:span[0]], line) || !s.token(line[span[0]:span[1]]) {
				return false
			}
			offset = span[1]
		}
		if !s.text(line[offset:], line) {
			return false
		}
		if s.summary {
			s.label.WriteByte('\n')
		}
	}
	return s.fence == 0 && !s.comment && !s.summary && len(s.frames) == 0
}

var hostedBacktickRun = regexp.MustCompile("`+")

// hostedVisiblePrefixTokens requires unambiguous inline-code boundaries before
// a progress block. Markdown code spans use equal-length backtick runs. Do not
// let a literal closer discharge an open HTML scope. In an existing HTML
// scope, a span with an opening tag can depend on Markdown block context;
// refuse that ambiguity, rather than allowing it to hide an opening scope.
func hostedVisiblePrefixTokens(line string, tags [][]int, insideHTML bool) ([][]int, bool) {
	ticks := hostedBacktickRun.FindAllStringIndex(line, -1)
	if len(ticks) == 0 {
		return tags, true
	}
	next := make([]int, len(ticks))
	lastByLength := make(map[int]int)
	for i := len(ticks) - 1; i >= 0; i-- {
		length := ticks[i][1] - ticks[i][0]
		next[i] = lastByLength[length]
		lastByLength[length] = i + 1
	}
	visible := tags[:0]
	tagIndex := 0
	for tickIndex := 0; tickIndex < len(ticks); tickIndex++ {
		tick := ticks[tickIndex]
		for tagIndex < len(tags) && tags[tagIndex][1] <= tick[0] {
			token := line[tags[tagIndex][0]:tags[tagIndex][1]]
			if token == "<!--" || hostedComparisonTag.MatchString(token) && !strings.HasPrefix(token, "</") {
				insideHTML = true
			}
			visible = append(visible, tags[tagIndex])
			tagIndex++
		}
		if tagIndex < len(tags) && tags[tagIndex][0] <= tick[0] {
			// A run inside the HTML token is an attribute literal, not
			// the beginning of a Markdown code span.
			continue
		}
		backslashes := 0
		for i := tick[0] - 1; i >= 0 && line[i] == '\\'; i-- {
			backslashes++
		}
		if backslashes%2 != 0 {
			if tick[1]-tick[0] != 1 {
				return nil, false
			}
			continue
		}
		if next[tickIndex] == 0 {
			// An unmatched run could open a multi-line span across the
			// progress boundary. This prefix check does not infer it.
			return nil, false
		}
		closeIndex := next[tickIndex] - 1
		end := ticks[closeIndex][1]
		for tagIndex < len(tags) && tags[tagIndex][0] < end {
			tag := tags[tagIndex]
			token := line[tag[0]:tag[1]]
			if tag[1] > end || insideHTML && !strings.HasPrefix(token, "</") {
				return nil, false
			}
			tagIndex++
		}
		tickIndex = closeIndex
	}
	return append(visible, tags[tagIndex:]...), true
}

// ResolveHostedComparison identifies only an explicit full-PR comparison in an
// already resolved publication. It does not establish coverage or admission.
// Unknown, malformed or contradictory declarations never become a guessed base.
func ResolveHostedComparison(publication HostedPublication, headSHA, parentSHA, mergeBaseSHA string) (baseSHA string, proven bool) {
	for _, sha := range []string{headSHA, parentSHA, mergeBaseSHA} {
		if !validSHA(sha) || sha != strings.ToLower(sha) {
			return "", false
		}
	}
	if publication.State != "attributed" {
		return "", false
	}
	if publication.StandingZero != nil {
		z := publication.StandingZero
		if !validStandingZero(z) || len(publication.Batches) != 0 || len(publication.Roots) != 0 || len(publication.EligibleReviews) != 0 || publication.PublicationID != "" || publication.ProviderAttemptID != "" || z.HeadSHA != headSHA || z.BaseSHA != parentSHA && z.BaseSHA != mergeBaseSHA {
			return "", false
		}
		return z.BaseSHA, true
	}
	if len(publication.Batches) == 0 || len(publication.Batches) > 200 {
		return "", false
	}
	scanner := hostedComparisonScanner{head: headSHA, parent: parentSHA, merge: mergeBaseSHA}
	for _, batch := range publication.Batches {
		if !validBody(batch.Body) {
			return "", false
		}
		if !scanner.body(batch.Body) {
			return "", false
		}
	}
	return scanner.base, scanner.base != ""
}
