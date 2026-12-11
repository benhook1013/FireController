package reviewprovider

import (
	"net/http"
	"testing"
	"time"
)

func TestRecentGitHubAnswersSelectsOnePR(t *testing.T) {
	now := time.Now().UTC()
	h := http.Header{"X-Ratelimit-Remaining": {"12"}}
	recordGitHubAnswer(now, "/repos/o/r/pulls/7731", &http.Response{StatusCode: 502, Header: h}, false)
	recordGitHubAnswer(now, "/repos/o/r/pulls/77", &http.Response{StatusCode: 200}, false)
	recordGitHubAnswer(now, "/repos/o/r/issues/7731/comments", nil, true)
	got := RecentGitHubAnswers(7731, now.Add(-time.Second), 10)
	if len(got) != 2 || !got[0].Gated || got[1].Status != 502 || got[1].Remaining != 12 {
		t.Fatalf("got %+v", got)
	}
}
