package reviewprovider

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// HostedAllowanceSnapshot is one explicitly complete scoped comment history.
// Repository/PR selection and observation freshness belong to its trusted caller.
type HostedAllowanceSnapshot struct {
	IssueComments []IssueComment
	Complete      bool
	ObservedAt    time.Time
}

// HostedAllowanceObservation retains only an attributed provider observation.
// Neither observed state grants execution, numeric capacity or billing proof.
// RetryNotBefore includes rounding uncertainty; it is not an exact quota reset.
type HostedAllowanceObservation struct {
	State             string
	Reason            string
	QueryCommentID    int64
	ResponseCommentID int64
	QueryCreatedAt    time.Time
	ResponseCreatedAt time.Time
	RetryNotBefore    time.Time
}

// HostedAllowanceQueryBody generates exactly one non-review command, bound to
// the same immutable operation/attempt/head identity as the final review intent.
func HostedAllowanceQueryBody(intent HostedTriggerIntent) (string, error) {
	if _, err := HostedTriggerBody(intent); err != nil {
		return "", err
	}
	return "@coderabbitai rate limit\n\n<!-- firecontroller-allowance-query v1 operation=" + intent.OperationID + " attempt=" + intent.AttemptID + " head=" + intent.HeadSHA + " -->", nil
}

var hostedAllowanceCooldown = regexp.MustCompile(`^<!-- This is an auto-generated reply by CodeRabbit -->\nYour \[plan\]\(https://docs\.coderabbit\.ai/management/plans(?:#fair-usage-limits-policy)?\) includes PR reviews subject to \[rate limits\]\(https://docs\.coderabbit\.ai/management/plans#rate-limits\)\. More reviews will be available in ([1-9][0-9]{0,4}) (minute|minutes|second|seconds)\.$`)

// Chat throttling is independent of PR-review allowance. A reply is a chat
// limit when it carries the generated "Rate Limit Exceeded" heading; its wait is
// then read tolerantly, because CodeRabbit keeps rewording it (paragraphs added 7
// Dec 2026, "3 minutes and 0 seconds" on 8 Dec). Either the relative "Please wait
// **...**" sentence (any mix of hours/minutes/seconds, zero parts and singular
// units allowed) or the absolute "after **YYYY-MM-DD HH:MM:SS UTC**" time is
// enough; when both are present the later deadline wins. Only a recognised reply
// with no readable wait falls back to the provider's whole hourly window.
const hostedChatLimitHeading = hostedAllowanceGeneratedEnvelope + "<!-- This is an auto-generated reply by CodeRabbit -->\n### Rate Limit Exceeded\n"

const hostedChatLimitFallback = time.Hour

// hostedChatLimitMinimum keeps a parsed wait at least as long as the burst pause
// CodeRabbit applies on its own; waiting longer is always safe.
const hostedChatLimitMinimum = 62 * time.Second

var (
	hostedChatLimitLogin    = regexp.MustCompile("`@([A-Za-z0-9][A-Za-z0-9-]{0,38})` ha(?:ve|s) exceeded the limit")
	hostedChatLimitWait     = regexp.MustCompile(`(?i)please wait \*\*([^*\n]{1,80})\*\*`)
	hostedChatLimitWaitPart = regexp.MustCompile(`(?i)\b([0-9]{1,4}) *(hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b`)
	hostedChatLimitWaitSep  = regexp.MustCompile(`(?i),|\band\b`)
	hostedChatLimitUntil    = regexp.MustCompile(`(?i)after \*\*([0-9]{4}-[0-9]{2}-[0-9]{2}[ T][0-9]{2}:[0-9]{2}:[0-9]{2}) ?UTC\*\*`)
)

// hostedChatLimit reads one chat rate-limit reply. ok reports the heading;
// login is the throttled account when named; delay is zero when no wait could
// be read. The delay is measured from createdAt and rounded up by a second.
func hostedChatLimit(body string, createdAt time.Time) (ok bool, login string, delay time.Duration) {
	if !strings.HasPrefix(body, hostedChatLimitHeading) {
		return false, "", 0
	}
	if m := hostedChatLimitLogin.FindStringSubmatch(body); m != nil {
		login = m[1]
	}
	if m := hostedChatLimitWait.FindStringSubmatch(body); m != nil {
		if wait, parsed := hostedChatLimitWaitDuration(m[1]); parsed {
			delay = wait + time.Second
		}
	}
	if m := hostedChatLimitUntil.FindStringSubmatch(body); m != nil && !createdAt.IsZero() {
		if until, err := time.Parse("2006-01-02 15:04:05", strings.Replace(m[1], "T", " ", 1)); err == nil {
			// A deadline outside the hourly window is a clock or wording fault:
			// ignore it rather than let it erase a readable relative wait.
			if wait := until.UTC().Sub(createdAt.Truncate(time.Second)) + time.Second; wait > delay && wait <= hostedChatLimitFallback {
				delay = wait
			}
		}
	}
	if delay <= 0 || delay > hostedChatLimitFallback {
		return true, login, 0
	}
	return true, login, max(delay, hostedChatLimitMinimum)
}

func hostedChatLimitWaitDuration(text string) (time.Duration, bool) {
	matches := hostedChatLimitWaitPart.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 || strings.TrimSpace(hostedChatLimitWaitSep.ReplaceAllString(hostedChatLimitWaitPart.ReplaceAllString(text, ""), "")) != "" {
		return 0, false
	}
	var total time.Duration
	for _, m := range matches {
		n, _ := strconv.Atoi(m[1])
		switch strings.ToLower(m[2])[0] {
		case 'h':
			total += time.Duration(n) * time.Hour
		case 'm':
			total += time.Duration(n) * time.Minute
		default:
			total += time.Duration(n) * time.Second
		}
	}
	return total, true
}

// HostedChatLimitUnparsed reports a recognised chat rate-limit reply whose wait
// could not be read, so its cooldown is the conservative fallback.
func HostedChatLimitUnparsed(body string, createdAt time.Time) bool {
	ok, _, delay := hostedChatLimit(body, createdAt)
	return ok && delay == 0
}

const hostedGeneratedReplyMarker = "<!-- This is an auto-generated reply by CodeRabbit -->\n"

// hostedAllowanceStatement reduces a generated reply to its marker and final
// paragraph. Since 8 Dec 2026 CodeRabbit may open with an acknowledgement
// ("@user I'll check ...") and a collapsed learnings block; the allowance
// sentence it answers with stays the last paragraph. Only that paragraph is
// read, so text before it can neither add nor hide an allowance fact; the
// exact grammar below still decides what the sentence means.
func hostedAllowanceStatement(reply string) string {
	body, ok := strings.CutPrefix(reply, hostedGeneratedReplyMarker)
	if !ok {
		return reply
	}
	cut := strings.LastIndex(body, "\n\n")
	if cut < 0 {
		return reply
	}
	// A second generated marker inside the reply is unknown wrapping: keep the
	// whole reply so the exact grammar refuses it.
	if strings.Contains(body[:cut], "<!-- coderabbit-ai-generated") || strings.Contains(body[:cut], hostedGeneratedReplyMarker) {
		return reply
	}
	return hostedGeneratedReplyMarker + body[cut+2:]
}

// hostedGeneratedPRCommentPrefix opens every CodeRabbit-generated PR comment
// ("auto-generated comment: summarize by coderabbit.ai", "...: review in
// progress...", "...by CodeRabbit for review status"). Chat replies open with
// the different "auto-generated reply" marker instead.
const hostedGeneratedPRCommentPrefix = "<!-- This is an auto-generated comment"

// hostedGeneratedPRComment reports a provider comment that is plainly one of
// CodeRabbit's PR comments rather than a chat reply: it opens (after the
// optional generated envelope) with the PR-comment marker and carries no reply
// marker anywhere. Since 11 Dec 2026 the "Review skipped" summary of a freshly
// opened PR can land between the allowance query and its reply (FireMUD #3536).
// Unmarked or reply-marked text is never skipped, so unknown reply wording
// still alerts as unsupported.
func hostedGeneratedPRComment(body string) bool {
	rest := strings.TrimPrefix(body, hostedAllowanceGeneratedEnvelope)
	return strings.HasPrefix(rest, hostedGeneratedPRCommentPrefix) && !strings.Contains(body, strings.TrimSuffix(hostedGeneratedReplyMarker, "\n"))
}

// HostedChatCooldownReason identifies chat backoff, never review allowance.
const HostedChatCooldownReason = "provider_chat_cooldown_observed"

var hostedAllowanceCommand = regexp.MustCompile(`(?i)@coderabbitai(?:[ \t]|$)`)

const hostedAllowanceAvailable = "<!-- This is an auto-generated reply by CodeRabbit -->\nYour [plan](https://docs.coderabbit.ai/management/plans#fair-usage-limits-policy) includes PR reviews subject to [rate limits](https://docs.coderabbit.ai/management/plans#rate-limits). Reviews are available now."
const hostedAllowanceAvailableBasePlan = "<!-- This is an auto-generated reply by CodeRabbit -->\nYour [plan](https://docs.coderabbit.ai/management/plans) includes PR reviews subject to [rate limits](https://docs.coderabbit.ai/management/plans#rate-limits). Reviews are available now."

// hostedAllowanceExempt is the 12 Dec 2026 answer on an org whose CodeRabbit
// plan bills per review (FireController #168 after the repo moved to the
// FireController-FireDevOps org): "PR reviews on this consumption plan are
// exempt from the included-review rate limit." Usage-based PR reviews have no
// per-developer hourly quota, so the reply proves a review may start now. The
// plan word varies with the plan (trial, usage-based, ...), so it is matched
// as one or more words; the rest of the sentence is exact. It arrived with
// one trailing newline, tolerated for this sentence only; the older sentences
// keep their exact no-suffix guard.
var hostedAllowanceExempt = regexp.MustCompile(`\A<!-- This is an auto-generated reply by CodeRabbit -->\nPR reviews on this [A-Za-z][A-Za-z-]*(?: [A-Za-z][A-Za-z-]*){0,2} plan are exempt from the included-review rate limit\.\n?\z`)

const hostedAllowanceGeneratedEnvelope = "<!-- coderabbit-ai-generated:v1 -->\n\n"

// ValidHostedAllowanceOutcome validates the retained result's shape and finite
// deadline. Identity, source attribution and current freshness remain separate.
// Unit-specific rounding is derived only from the exact provider reply grammar.
func ValidHostedAllowanceOutcome(o HostedAllowanceObservation) bool {
	if o.State == "available_observed" {
		return o.Reason == "provider_available_observed" && o.RetryNotBefore.IsZero()
	}
	delay := o.RetryNotBefore.Sub(o.ResponseCreatedAt)
	if o.Reason == HostedChatCooldownReason {
		return o.State == "cooldown_observed" && hostedTriggerTime(o.ResponseCreatedAt) && hostedTriggerTime(o.RetryNotBefore) && delay >= 62*time.Second && delay <= time.Hour && delay%time.Second == 0
	}
	return o.State == "cooldown_observed" && o.Reason == "provider_cooldown_observed" && hostedTriggerTime(o.ResponseCreatedAt) && hostedTriggerTime(o.RetryNotBefore) && delay >= 2*time.Second && delay <= 24*time.Hour && delay%time.Second == 0
}

// ResolveHostedAllowance performs no I/O. It recognizes only the independently
// observed availability/cooldown grammar, never infers numeric allowance and never
// adopts an edited query/reply or incomplete history as current provider proof.
func ResolveHostedAllowance(snapshot HostedAllowanceSnapshot, intent HostedTriggerIntent, postingAuthor, providerAuthor Author, earliestPosting time.Time) (HostedAllowanceObservation, error) {
	result := HostedAllowanceObservation{State: "unproven", Reason: "allowance_not_proven"}
	body, err := HostedAllowanceQueryBody(intent)
	if err != nil || !publicationValidActor(providerAuthor) || publicationActor(postingAuthor, providerAuthor) {
		return result, invalidSelector()
	}
	query, err := recoverHostedCommand(snapshot.IssueComments, snapshot.Complete, intent, postingAuthor, earliestPosting, snapshot.ObservedAt, body, "firecontroller-allowance-query")
	if err != nil {
		return result, err
	}
	if query.State != "adopted" {
		if query.State == "ambiguous" {
			result.State, result.Reason = "ambiguous", "conflicting_query_evidence"
		} else if !snapshot.Complete {
			result.Reason = "incomplete_collection"
		}
		return result, nil
	}
	result.QueryCommentID, result.QueryCreatedAt = query.CommentID, query.CreatedAt
	// A competing command closes causal attribution to this query. An edited
	// older command has unknown original bytes, so close at the query itself.
	var closing time.Time
	for _, comment := range snapshot.IssueComments {
		if comment.ID == query.CommentID || publicationActor(comment.Author, providerAuthor) {
			continue
		}
		// Relevant edits may have removed a competing command. Foreign Bot
		// reports without any current provider mention are non-request
		// authorities under the same policy as review publication.
		if !comment.UpdatedAt.Equal(comment.CreatedAt) && !comment.UpdatedAt.Before(query.CreatedAt) && !publicationUnrelatedBotReport(comment, postingAuthor) {
			when := comment.CreatedAt
			if when.Before(query.CreatedAt) {
				when = query.CreatedAt
			}
			if closing.IsZero() || when.Before(closing) {
				closing = when
			}
			continue
		}
		command := false
		for _, line := range publicationVisibleLines(comment.Body) {
			if hostedAllowanceCommand.MatchString(line) {
				command = true
				break
			}
		}
		if !command {
			continue
		}
		when := comment.CreatedAt
		if when.Before(query.CreatedAt) {
			if comment.UpdatedAt.Before(query.CreatedAt) {
				continue
			}
			when = query.CreatedAt
		}
		if closing.IsZero() || when.Before(closing) {
			closing = when
		}
	}
	var response *IssueComment
	var responseState, responseReason string
	var responseDelay time.Duration
	unsupported := false
	for index := range snapshot.IssueComments {
		comment := &snapshot.IssueComments[index]
		if !publicationActor(comment.Author, providerAuthor) || !comment.CreatedAt.After(query.CreatedAt) || !closing.IsZero() && !comment.CreatedAt.Before(closing) {
			continue
		}
		// CodeRabbit's own PR comments (summary, review skipped/status) are
		// not answers to the query, and it edits them as the review state
		// moves. Skip them, edited or not; anything else stays a candidate.
		if hostedGeneratedPRComment(comment.Body) {
			continue
		}
		// Full comment validation and <=ObservedAt were established by recovery.
		// Unknown or edited provider replies cannot be discarded in favour of an
		// apparent supported answer from the same otherwise uncorrelated window.
		if !comment.UpdatedAt.Equal(comment.CreatedAt) {
			unsupported = true
			continue
		}
		state, delay := "available_observed", time.Duration(0)
		reason := "provider_available_observed"
		// One observed envelope may precede the exact existing grammar. Do not
		// normalize whitespace or strip arbitrary, repeated or embedded comments.
		reply := hostedAllowanceStatement(strings.TrimPrefix(comment.Body, hostedAllowanceGeneratedEnvelope))
		if chat, login, wait := hostedChatLimit(comment.Body, comment.CreatedAt); chat {
			if login != "" && login != postingAuthor.Login {
				unsupported = true
				continue
			}
			state, reason, delay = "cooldown_observed", HostedChatCooldownReason, wait
			if wait == 0 {
				delay = hostedChatLimitFallback
			}
		} else if reply != hostedAllowanceAvailable && reply != hostedAllowanceAvailableBasePlan && !hostedAllowanceExempt.MatchString(reply) {
			match := hostedAllowanceCooldown.FindStringSubmatch(reply)
			if match == nil {
				unsupported = true
				continue
			}
			count, parseErr := strconv.ParseInt(match[1], 10, 64)
			unit, maximum := time.Second, int64(86399)
			if match[2] == "minute" || match[2] == "minutes" {
				unit, maximum = time.Minute, 1439
			}
			singular := match[2] == "minute" || match[2] == "second"
			if parseErr != nil || count < 1 || count > maximum || (count == 1) != singular {
				unsupported = true
				continue
			}
			delay = time.Duration(count+1) * unit
			state, reason = "cooldown_observed", "provider_cooldown_observed"
		}
		if response != nil {
			result.State, result.Reason = "ambiguous", "conflicting_allowance_replies"
			return result, nil
		}
		response = comment
		responseState, responseReason, responseDelay = state, reason, delay
	}
	if unsupported {
		result.Reason = "allowance_reply_unsupported"
		return result, nil
	}
	if response == nil {
		if !closing.IsZero() {
			result.Reason = "query_window_closed"
		}
		return result, nil
	}
	var retry time.Time
	if responseState == "cooldown_observed" {
		retry = response.CreatedAt.Add(responseDelay)
		if !ValidHostedAllowanceOutcome(HostedAllowanceObservation{State: responseState, Reason: responseReason, ResponseCreatedAt: response.CreatedAt, RetryNotBefore: retry}) {
			result.Reason = "allowance_reply_unsupported"
			return result, nil
		}
	}
	result.State, result.Reason = responseState, responseReason
	result.ResponseCommentID, result.ResponseCreatedAt, result.RetryNotBefore = response.ID, response.CreatedAt, retry
	return result, nil
}
