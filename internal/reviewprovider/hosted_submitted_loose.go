package reviewprovider

import (
	"regexp"
	"strconv"
	"strings"
)

// CodeRabbit changes its review layout often. The strict envelope parsers
// accept the layouts seen so far; this one reads the same facts from any
// layout instead: the generated marker, one Run ID, the reviewed head, the
// counted list of selected files and, when present, the actionable count.
// It never reads text inside prompt or example blocks, and every fact must be
// unambiguous: one Run ID, every head claim (comparison line, configured
// commit or file) naming the reviewed head, and no file both selected and
// ignored. Wording and block order are not facts and are ignored.

var looseSelectedHeader = regexp.MustCompile(`Files selected for processing: (0|[1-9][0-9]{0,4})$`)
var looseTag = regexp.MustCompile(`<[^<>]*>`)

// parseSubmittedReviewLoose returns count -1 when the review states no
// actionable count; the attached inline roots are then the inventory.
func parseSubmittedReviewLoose(body, head string) (run string, count int, selected map[string]bool, ok bool) {
	count = -1
	if !validBody(body) {
		return
	}
	lines, sound := findingLines(body)
	if !sound {
		return
	}
	first := -1
	for i, line := range lines {
		if line.text != "" {
			first = i
			break
		}
	}
	if first < 0 || lines[first].text != "<!-- coderabbit-ai-generated:v1 -->" {
		return
	}
	headSeen, counts, ignored := false, 0, map[string]bool{}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if line.hidden && !line.code && strings.Contains(line.text, "cr-comment") {
			// A finding marker inside an HTML comment cannot be placed.
			return "", -1, nil, false
		}
		if line.hidden || line.quote != 0 {
			continue
		}
		if line.text == "<details>" {
			end, valid := findingBlock(lines, i, 0)
			if !valid {
				return
			}
			if label := hostedComparisonLabel(nextFindingText(lines, i+1, end)); strings.HasPrefix(label, "prompt") || label == "example" {
				i = end
				continue
			}
		}
		if match := standingRunID.FindStringSubmatch(line.text); match != nil {
			if run != "" && run != match[1] {
				return "", -1, nil, false
			}
			run = match[1]
		}
		for prefix, kind := range map[string]string{"- **Commit**: ": "commit", "- **File**: ": "blob"} {
			if value, found := strings.CutPrefix(line.text, prefix); found {
				if configured, proven := standingConfigurationHead(value, kind); !proven || configured != head {
					return "", -1, nil, false
				}
			}
		}
		if match := standingIgnoredFile.FindStringSubmatch(line.text); match != nil {
			ignored[match[1]] = true
		}
		if match := hostedComparisonLine.FindStringSubmatch(line.text); match != nil {
			if strings.Trim(match[2], "`") != head {
				return "", -1, nil, false
			}
			headSeen = true
		}
		if strings.Contains(line.text, "Actionable comments posted") {
			match := publicationActionable.FindStringSubmatch(line.text)
			if match == nil {
				return "", -1, nil, false
			}
			count = publicationActionableCount(match)
			counts++
		}
		if match := looseSelectedHeader.FindStringSubmatch(strings.TrimSpace(looseTag.ReplaceAllString(line.text, ""))); match != nil && strings.HasPrefix(line.text, "<summary>") {
			if selected != nil {
				return "", -1, nil, false
			}
			total, _ := strconv.Atoi(match[1])
			end, valid := findingBlock(lines, i-1, 0)
			if !valid || i == 0 || lines[i-1].text != "<details>" {
				return "", -1, nil, false
			}
			selected = map[string]bool{}
			for j := i + 1; j < end; j++ {
				if lines[j].hidden {
					continue
				}
				if path := standingFile.FindStringSubmatch(lines[j].text); path != nil {
					if !validRepoPath(path[1]) || selected[path[1]] {
						return "", -1, nil, false
					}
					selected[path[1]] = true
				}
			}
			if total == 0 || len(selected) != total {
				return "", -1, nil, false
			}
			i = end
		}
	}
	// The review-status footer proves the body was not cut short; only a
	// publication marker may follow it.
	footer := false
	for _, line := range lines {
		switch {
		case line.text == "":
		case line.text == "<!-- This is an auto-generated comment by CodeRabbit for review status -->" && line.quote == 0:
			footer = true
		case footer && publicationMarker.MatchString(line.text):
		default:
			footer = false
		}
	}
	if !footer || run == "" || !headSeen || selected == nil || counts > 1 || count > 200 {
		return "", -1, nil, false
	}
	for path := range ignored {
		if selected[path] {
			return "", -1, nil, false
		}
	}
	return run, count, selected, true
}
