package reviewexec

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
)

func TestAutomaticDependenciesReuseSharedAncestorWithinSnapshot(t *testing.T) {
	f := schedulingFixture(t)
	frame := frontFrame{repository: 1, prefix: []frontPull{{Number: 2, HeadSHA: "parent"}, {Number: 4, HeadSHA: "intermediate", ParentPullNumber: 2}}}
	for pull := int64(10); pull < 60; pull++ {
		parent := int64(2)
		if pull%2 == 0 {
			parent = 4
		}
		frame.prefix = append(frame.prefix, frontPull{Number: pull, ParentPullNumber: parent})
	}
	if err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		memo := make(map[int64][]any)
		index := frontPullIndex(frame)
		reads := 0
		for pull := int64(10); pull < 60; pull++ {
			direct, err := automaticDependenciesWithFrame(ctx, tx, attemptProject, pull, "hosted", frame, true, nil, nil)
			if err != nil {
				return err
			}
			cached, err := automaticDependenciesWithAncestorRead(pull, frame, true, index, memo, func(p frontPull) ([]any, error) {
				reads++
				return readAutomaticAncestorFacts(ctx, tx, attemptProject, "hosted", frame.repository, p)
			})
			if err != nil {
				return err
			}
			if encoded(direct) != encoded(cached) {
				return fmt.Errorf("pull %d: planning facts changed: direct %v, memo %v", pull, direct, cached)
			}
		}
		if reads != 2 {
			return fmt.Errorf("evaluated %d ancestors, want exactly two across all siblings", reads)
		}
		if len(memo) != 2 {
			return fmt.Errorf("memo has %d entries, want exactly two shared ancestors", len(memo))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
