package reviewexec

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
)

// A parent's review progress must not re-trigger an automatic review of an
// unchanged stacked child; only the parent's source identity belongs in the
// child's intent.
func TestParentReviewRoundKeepsUnchangedChildIntent(t *testing.T) {
	for _, channel := range []string{"hosted", "cli"} {
		t.Run(channel, func(t *testing.T) {
			f := schedulingFixture(t)
			admissionSQL(t, f, `UPDATE review_execution_config SET body_json=json_set(body_json,'$.mode','stacked') WHERE project_id=?`, attemptProject)
			now, parentHead, childHead := stamp(), strings.Repeat("a", 40), strings.Repeat("c", 40)
			frame := func(head string) {
				prefix := []frontPull{
					{Number: 2, State: "open", HeadSHA: head, BaseSHA: strings.Repeat("b", 40), BaseRef: "main", ParentSHA: strings.Repeat("b", 40), ObservedAt: now},
					{Number: 4, State: "open", HeadSHA: childHead, BaseSHA: head, BaseRef: "two", ParentPullNumber: 2, ParentSHA: head, ObservedAt: now},
				}
				raw, err := json.Marshal(prefix)
				if err != nil {
					t.Fatal(err)
				}
				admissionSQL(t, f, `DELETE FROM review_front_frames WHERE project_id=? AND channel=?`, attemptProject, channel)
				admissionSQL(t, f, `INSERT INTO review_front_frames VALUES(?,?,801,1,?,?,1,'',?)`, attemptProject, channel, now, now, string(raw))
			}
			bases := func() (parent, child string) {
				t.Helper()
				if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
					var err error
					if parent, err = automaticPullBasisChannel(ctx, tx, attemptProject, 2, channel); err != nil {
						return err
					}
					child, err = automaticPullBasisChannel(ctx, tx, attemptProject, 4, channel)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return parent, child
			}
			frame(parentHead)
			parentBefore, childBefore := bases()
			// A parent review round closes its control; its own intent changes.
			zero := int64(0)
			if _, err := f.e.ConfigureRoundControl(t.Context(), f.scope(t, attemptProject, f.admin, true), "parent-round-"+channel, 2, channel, RoundControlRequest{ExpectedRevision: &zero, Action: "close"}); err != nil {
				t.Fatal(err)
			}
			parentAfter, childAfter := bases()
			if parentAfter == parentBefore {
				t.Fatal("fixture did not change the parent's review state")
			}
			if childAfter != childBefore {
				t.Fatal("a parent review round changed the unchanged child's intent")
			}
			// A new parent head is a real source change for the child.
			frame(strings.Repeat("d", 40))
			if _, childMoved := bases(); childMoved == childBefore {
				t.Fatal("a parent source change did not change the child's intent")
			}
		})
	}
}
