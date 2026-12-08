package reviewprovider

import "time"

// The complete snapshot and exact original trigger are already validated by
// ResolveHostedPublication. A rejection proves no completed review or credit.
func publicationRateLimited(snapshot HostedPublicationSnapshot, result HostedPublication, provider Author, closing time.Time) bool {
	return !publicationCommandRejected(snapshot, result, provider, closing, "Review rate limited.").IsZero()
}

func publicationSkipped(snapshot HostedPublicationSnapshot, result HostedPublication, provider Author, closing time.Time) bool {
	return !publicationCommandRejected(snapshot, result, provider, closing, "Review skipped.").IsZero()
}

func publicationCommandRejected(snapshot HostedPublicationSnapshot, result HostedPublication, provider Author, closing time.Time, outcome string) time.Time {
	inside := func(at time.Time) bool {
		return at.After(result.Trigger.CreatedAt) && (closing.IsZero() || at.Before(closing))
	}
	for _, review := range snapshot.Reviews {
		if publicationActor(review.Author, provider) && (review.State == "pending" || inside(review.SubmittedAt)) {
			return time.Time{}
		}
	}
	for _, comment := range snapshot.ReviewComments {
		if publicationActor(comment.Author, provider) && (inside(comment.CreatedAt) || inside(comment.UpdatedAt)) {
			return time.Time{}
		}
	}
	var refusedAt time.Time
	for _, comment := range snapshot.IssueComments {
		if !publicationActor(comment.Author, provider) || !inside(comment.UpdatedAt) {
			continue
		}
		if !inside(comment.CreatedAt) {
			// A standing summary carrying fresh completion proof contradicts a
			// claim that the command was rejected before execution.
			if _, ok := parseStandingZero(comment.Body); ok {
				return time.Time{}
			}
			continue
		}
		if !standingCommandReply(comment.Body, "⚠️ Action not completed", outcome) &&
			!standingCommandReply(comment.Body, "Action not completed", outcome) {
			return time.Time{}
		}
		if !refusedAt.IsZero() {
			return time.Time{}
		}
		refusedAt = comment.UpdatedAt
	}
	return refusedAt
}

// publicationChatLimited reports that CodeRabbit refused the trigger itself at
// the chat limit ("didn't process this message and won't process it later").
// Without this the attempt waits forever for a review that will never come
// (FireController #135, 8 Dec 2026). Only provider review activity between the
// trigger and that reply means the command ran; later activity (replies to
// routed threads, other reviews) cannot undo an explicit refusal.
func publicationChatLimited(snapshot HostedPublicationSnapshot, result HostedPublication, provider, posting Author, closing time.Time) bool {
	inside := func(at time.Time) bool {
		return at.After(result.Trigger.CreatedAt) && (closing.IsZero() || at.Before(closing))
	}
	var refusedAt time.Time
	for _, comment := range snapshot.IssueComments {
		if !publicationActor(comment.Author, provider) || !inside(comment.CreatedAt) {
			continue
		}
		if chat, login, _ := hostedChatLimit(comment.Body, comment.CreatedAt); chat && (login == "" || login == posting.Login) && (refusedAt.IsZero() || comment.CreatedAt.Before(refusedAt)) {
			refusedAt = comment.CreatedAt
		}
	}
	if refusedAt.IsZero() {
		return false
	}
	before := func(at time.Time) bool { return at.After(result.Trigger.CreatedAt) && !at.After(refusedAt) }
	for _, review := range snapshot.Reviews {
		if publicationActor(review.Author, provider) && before(review.SubmittedAt) {
			return false
		}
	}
	for _, comment := range snapshot.ReviewComments {
		if publicationActor(comment.Author, provider) && before(comment.CreatedAt) {
			return false
		}
	}
	return true
}
