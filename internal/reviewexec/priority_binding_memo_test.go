package reviewexec

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestPriorityBindingMemoSharesResultsWithinAPass(t *testing.T) {
	ctx := withPriorityBindingMemo(t.Context())
	memo := ctx.Value(priorityBindingMemoKey{}).(*priorityBindingMemo)
	calls := 0
	fail := true
	binding := memo.wrap(func(context.Context, *sql.Tx, Operation) (bool, error) {
		calls++
		if fail {
			fail = false
			return false, errors.New("transient")
		}
		return true, nil
	})
	o := Operation{ID: "review_operation_a", Revision: 3, UpdatedAt: "t1"}
	if _, err := binding(ctx, nil, o); err == nil {
		t.Fatal("error not returned")
	}
	for range 3 {
		if valid, err := binding(ctx, nil, o); err != nil || !valid {
			t.Fatal(valid, err)
		}
	}
	if calls != 2 {
		t.Fatal("errors must not be cached and results must be shared", calls)
	}
	o.Revision = 4
	if _, err := binding(ctx, nil, o); err != nil || calls != 3 {
		t.Fatal("a changed operation must be rechecked", calls, err)
	}
}
