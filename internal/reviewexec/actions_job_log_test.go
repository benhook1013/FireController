package reviewexec

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/FireController-FireDevOps/FireController/internal/reviewprovider"
)

func TestProjectActionsJobLogTrimsEarliestExcerptsToTheAnswerBound(t *testing.T) {
	request := &actionsDiagnosticRequest{jobID: 9, offset: -1, binding: actionsDiagnosticBinding{project: "project_x", repository: "owner/repo", repositoryID: 1}}
	facts := reviewprovider.ActionsJobLog{JobID: 9, TotalBytes: 1 << 20, NextOffset: -1}
	for i := 0; i < 6; i++ {
		window := []reviewprovider.ActionsJobLogLine{}
		for j := 0; j < 80; j++ {
			window = append(window, reviewprovider.ActionsJobLogLine{Offset: int64(i*100000 + j*400), Text: strings.Repeat("y", 400)})
		}
		facts.Excerpts = append(facts.Excerpts, window)
	}
	facts.Tail = facts.Excerpts[5][:40]
	out, err := projectActionsJobLog(request, facts)
	raw, _ := json.Marshal(out)
	if err != nil || len(raw)+1 > ActionsJobLogBytes || out.OmittedText == 0 || len(out.Excerpts)+out.OmittedText != 6 || out.MoreFailures[0] != int64((out.OmittedText-1)*100000) || out.Tail == nil || out.Excerpts[len(out.Excerpts)-1].Offset != 500000 {
		t.Fatal(len(raw), out.OmittedText, out.MoreFailures, err)
	}
	if _, err := projectActionsJobLog(request, reviewprovider.ActionsJobLog{JobID: 8}); err == nil {
		t.Fatal("another job's log was accepted")
	}
}
