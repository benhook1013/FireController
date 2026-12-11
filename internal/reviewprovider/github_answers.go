package reviewprovider

import (
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// GitHubAnswer is one recent GitHub API answer as the controller saw it: the
// request path (no query or credential), status and rate-limit facts. Status
// zero means no answer arrived (a transport failure or a local gate).
type GitHubAnswer struct {
	At        time.Time
	Path      string
	Status    int
	Remaining int64
	Gated     bool
}

const githubAnswerCapacity = 2048

var githubAnswers = struct {
	mu   sync.Mutex
	ring [githubAnswerCapacity]GitHubAnswer
	next int
	full bool
}{}

func recordGitHubAnswer(now time.Time, path string, response *http.Response, gated bool) {
	answer := GitHubAnswer{At: now.UTC(), Path: path, Remaining: -1, Gated: gated}
	if response != nil {
		answer.Status = response.StatusCode
		answer.Remaining = quotaNumber(response.Header, "X-RateLimit-Remaining")
	}
	githubAnswers.mu.Lock()
	githubAnswers.ring[githubAnswers.next] = answer
	githubAnswers.next = (githubAnswers.next + 1) % githubAnswerCapacity
	githubAnswers.full = githubAnswers.full || githubAnswers.next == 0
	githubAnswers.mu.Unlock()
}

var githubPullPath = regexp.MustCompile(`/(?:pulls|issues)/([0-9]+)(?:/|$)`)

// RecentGitHubAnswers returns, newest first, at most limit answers since the
// given time whose path names PR pull (any repository), or every answer when
// pull is zero. It is a process-local memory: a restart empties it.
func RecentGitHubAnswers(pull int64, since time.Time, limit int) []GitHubAnswer {
	githubAnswers.mu.Lock()
	defer githubAnswers.mu.Unlock()
	count := githubAnswers.next
	if githubAnswers.full {
		count = githubAnswerCapacity
	}
	var out []GitHubAnswer
	want := strconv.FormatInt(pull, 10)
	for i := 0; i < count && len(out) < limit; i++ {
		a := githubAnswers.ring[(githubAnswers.next-1-i+githubAnswerCapacity)%githubAnswerCapacity]
		if a.At.Before(since) {
			continue
		}
		if pull != 0 {
			match := githubPullPath.FindStringSubmatch(a.Path)
			if match == nil || match[1] != want {
				continue
			}
		}
		out = append(out, a)
	}
	return out
}
