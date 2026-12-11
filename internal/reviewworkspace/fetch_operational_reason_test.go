package reviewworkspace

import (
	"errors"
	"testing"
)

func TestRetainedUnindexedPackLimitClassification(t *testing.T) {
	if !IsRetainedUnindexedPackLimit(errors.Join(errMaterialize, errRetainedUnindexedPackLimit)) {
		t.Fatal("wrapped retained-pack limit was not recognized")
	}
	for _, err := range []error{nil, errMaterialize, errors.New(errRetainedUnindexedPackLimit.Error())} {
		if IsRetainedUnindexedPackLimit(err) {
			t.Fatal("ordinary or textual failure was mistaken for retained-pack capacity")
		}
	}
}
