package reviewprovider

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
)

// CLIContext identifies the comparison and owned detached workspace selected by
// the runner. The runner separately verifies its immutable Git object identity.
type CLIContext struct {
	BaseBranch       string
	WorkingDirectory string
}

type ParsedFinding struct {
	Title, Detail, Severity, Path string
	StartLine, EndLine            int64
}

// ParsedReview contains derived plain evidence, never provider instructions or
// diagnostics. Complete describes a valid completed capture, not policy credit.
type ParsedReview struct {
	Outcome          string
	Complete         bool
	Findings         []ParsedFinding
	ReviewedFiles    []string
	ReportedFindings int64
	CoverageLimits   []string `json:"coverage_limits,omitempty"`
}

// CLIUnreviewedFilesLimit is the retained marker for a CodeRabbit warning terminal.
const (
	CLIUnreviewedFilesLimit = "CodeRabbit reported unreviewed files."
	CLIIdentityTimeoutLimit = "CodeRabbit provider identity verification timed out."
)

// MaxFindingTitleBytes retains full provider titles under a bounded shared budget.
const MaxFindingTitleBytes = 4 << 10

// MaxFindingDetailBytes bounds one finding's retained text. It is generous so
// no provider finding is cut or refused for length alone (a CodeRabbit comment
// with attached CI logs reached 26 KB); the 2 MiB evidence budget per review
// remains the aggregate guard and fails visibly instead of dropping text.
const MaxFindingDetailBytes = 1 << 20

const (
	cliCaptureMax       = 16 << 20
	cliLineMax          = 256 << 10
	cliEventsMax        = 4096
	cliFindingMax       = 100
	cliReviewedFilesMax = 10000
)

// ParseCLIReview parses bounded structured JSONL without running commands or
// consulting configuration, the filesystem, credentials or provider state.
func ParseCLIReview(capture []byte, exitCode int, expected CLIContext) (ParsedReview, error) {
	return parseCLIReview(capture, exitCode, expected, true)
}

// ParseCLIReviewArtifact verifies the structure and expected comparison ref
// of an already-retained artifact. Unlike ParseCLIReview, it has no independent
// workspace path; its reported working directory is shape-checked, not bound.
func ParseCLIReviewArtifact(capture []byte, exitCode int, comparisonRef string) (ParsedReview, error) {
	return parseCLIReview(capture, exitCode, CLIContext{BaseBranch: comparisonRef}, false)
}

func parseCLIReview(capture []byte, exitCode int, expected CLIContext, bindWorkspace bool) (ParsedReview, error) {
	result := ParsedReview{Outcome: "uncertain", Findings: []ParsedFinding{}, ReviewedFiles: []string{}}
	if exitCode != 0 {
		result.Outcome = "failed"
	}
	invalid := func() (ParsedReview, error) {
		return ParsedReview{}, &Error{Code: "provider_invalid_response", Message: "The CLI capture is not valid structured review evidence."}
	}
	if len(capture) > cliCaptureMax || !utf8.Valid(capture) {
		return invalid()
	}
	contexts, events, terminals := 0, 0, 0
	contextValid, findingsBeforeContext := false, false
	terminal := ""
	for len(capture) > 0 {
		line, rest, _ := bytes.Cut(capture, []byte{'\n'})
		capture = rest
		if len(line) > cliLineMax {
			return invalid()
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		events++
		if events > cliEventsMax || strictjson.Validate(line) != nil {
			return invalid()
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(line, &fields) != nil || fields == nil {
			return invalid()
		}
		text := make(map[string]string)
		for _, key := range []string{"type", "status", "outcome", "state", "errorType", "reviewType", "currentBranch", "baseBranch", "workingDirectory", "title", "comment", "severity", "fileName", "message"} {
			if raw, exists := fields[key]; exists {
				var value string
				if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &value) != nil {
					return invalid()
				}
				text[key] = value
			}
		}
		if text["type"] == "" {
			return invalid()
		}
		if raw, exists := fields["recoverable"]; exists {
			var value bool
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &value) != nil {
				return invalid()
			}
		}
		numbers := make(map[string]int64)
		for _, key := range []string{"startLine", "endLine", "findings"} {
			if raw, exists := fields[key]; exists {
				var value int64
				if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &value) != nil || value < 0 || key == "findings" && value > cliFindingMax || key != "findings" && value == 0 {
					return invalid()
				}
				numbers[key] = value
			}
		}
		var files []string
		if raw, exists := fields["reviewedFiles"]; exists {
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &files) != nil || files == nil || len(files) > cliReviewedFilesMax {
				return invalid()
			}
			seen := make(map[string]bool)
			for _, file := range files {
				if !cliPortablePath(file, false) || seen[file] {
					return invalid()
				}
				seen[file] = true
			}
		}
		switch text["type"] {
		case "review_context":
			contexts++
			if contexts > 1 || terminals != 0 || findingsBeforeContext {
				return invalid()
			}
			contextValid = cliProse(expected.BaseBranch, cliLineMax, true) &&
				cliProse(text["workingDirectory"], cliLineMax, true) &&
				(!bindWorkspace || text["workingDirectory"] == expected.WorkingDirectory) &&
				text["reviewType"] == "committed" && text["currentBranch"] == "HEAD" && text["baseBranch"] == expected.BaseBranch
		case "finding":
			if terminals != 0 || len(result.Findings) == cliFindingMax {
				return invalid()
			}
			if contexts == 0 {
				findingsBeforeContext = true
			}
			if _, exists := fields["comment"]; !exists || !cliProse(text["title"], MaxFindingTitleBytes, true) || !cliProse(text["comment"], MaxFindingDetailBytes, false) || !cliProse(text["severity"], cliLineMax, false) || !cliPortablePath(text["fileName"], true) || numbers["endLine"] != 0 && numbers["startLine"] > numbers["endLine"] {
				return invalid()
			}
			result.Findings = append(result.Findings, ParsedFinding{Title: text["title"], Detail: text["comment"], Severity: cliSeverity(text["severity"]), Path: text["fileName"], StartLine: numbers["startLine"], EndLine: numbers["endLine"]})
		case "complete", "error", "rate_limit", "rate_limited":
			terminals++
			if terminals != 1 {
				return invalid()
			}
			var valid bool
			terminal, valid = cliTerminal(text)
			if !valid {
				return invalid()
			}
			if terminal == "failed" && exitCode != 0 && contexts == 1 && contextValid && !findingsBeforeContext &&
				text["type"] == "error" && text["errorType"] == "connection" &&
				text["message"] == "Connection failed: Provider identity verification timed out. Please try again." {
				result.CoverageLimits = []string{CLIIdentityTimeoutLimit}
			}
			if text["outcome"] == "completed_with_warnings" {
				_, countPresent := fields["findings"]
				var unreviewed int64
				raw, unreviewedPresent := fields["unreviewedFileCount"]
				if contexts != 1 || !contextValid || findingsBeforeContext ||
					!countPresent || numbers["findings"] != int64(len(result.Findings)) ||
					!unreviewedPresent || json.Unmarshal(raw, &unreviewed) != nil || unreviewed < 1 {
					return invalid()
				}
				result.ReportedFindings, result.ReviewedFiles = numbers["findings"], files
				result.CoverageLimits = []string{CLIUnreviewedFilesLimit}
			}
			if terminal == "completed" {
				_, countPresent := fields["findings"]
				_, filesPresent := fields["reviewedFiles"]
				if exitCode == 0 && (contexts != 1 || !contextValid || findingsBeforeContext) || !countPresent || numbers["findings"] != int64(len(result.Findings)) || !filesPresent {
					return invalid()
				}
				result.ReportedFindings, result.ReviewedFiles = numbers["findings"], files
			}
		default:
			// Heartbeats, progress, status and unknown metadata cannot establish
			// completion, even if their prose or fields mention success.
		}
	}
	if terminal != "" && terminal != "completed" {
		result.Outcome = terminal
	} else if terminal == "completed" && exitCode == 0 {
		result.Outcome, result.Complete = "completed", true
	}
	return result, nil
}

func cliTerminal(fields map[string]string) (string, bool) {
	if fields["outcome"] == "completed_with_warnings" {
		if fields["type"] != "complete" || fields["status"] != "review_completed" ||
			fields["state"] != "" || fields["errorType"] != "" {
			return "", false
		}
		return "failed", true
	}
	var outcome string
	switch fields["type"] {
	case "rate_limit", "rate_limited":
		outcome = "rate_limited"
	case "error":
		outcome = cliTerminalState(fields["errorType"])
		if outcome == "" || outcome == "completed" {
			outcome = "failed"
		}
	}
	for _, key := range []string{"status", "outcome", "state", "errorType"} {
		value := cliTerminalState(fields[key])
		if value == "" {
			continue
		}
		if outcome != "" && outcome != value {
			return "", false
		}
		outcome = value
	}
	if outcome == "completed" && (fields["type"] != "complete" || fields["status"] != "review_completed" || fields["outcome"] != "completed") {
		return "", false
	}
	if outcome == "" {
		outcome = "uncertain"
	}
	return outcome, true
}

func cliTerminalState(value string) string {
	switch value {
	case "completed", "review_completed":
		return "completed"
	case "failed", "review_failed":
		return "failed"
	case "cancelled", "canceled":
		return "cancelled"
	case "rate_limit", "rate_limited":
		return "rate_limited"
	case "uncertain", "timeout":
		return "uncertain"
	}
	return ""
}

func cliProse(value string, max int, required bool) bool {
	if len(value) > max || !utf8.ValidString(value) || required && strings.TrimSpace(value) == "" {
		return false
	}
	return strings.IndexFunc(value, func(c rune) bool { return unicode.IsControl(c) && c != '\t' && c != '\r' && c != '\n' }) < 0
}

func cliPortablePath(value string, empty bool) bool {
	if value == "" {
		return empty
	}
	if len(value) > 1024 || !utf8.ValidString(value) || strings.ContainsAny(value, "\\:") || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return false
	}
	for _, component := range strings.Split(value, "/") {
		if component == "" || component == "." || component == ".." {
			return false
		}
	}
	return true
}

func cliSeverity(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "trivial", "info":
		return "info"
	case "minor", "low":
		return "low"
	case "medium":
		return "medium"
	case "major", "high":
		return "high"
	case "critical":
		return "critical"
	}
	return "unknown"
}
