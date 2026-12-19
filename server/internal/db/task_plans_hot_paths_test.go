package db

import (
	"context"
	"testing"
)

// The containment prefilters are part of the hot-path SQL on every manager. Exercise all of them against a real
// schema even when no plan matches, so a malformed JSONB predicate cannot hide behind skipped integration tests.
func TestTaskPlanJSONBContainmentQueriesRun(t *testing.T) {
	d, ctx := open(t), context.Background()
	if rows, err := d.TaskPlansWithOpenWriteScopes(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("open write scopes: rows=%d err=%v", len(rows), err)
	}
	if rows, err := d.StartedTaskPlansForTodo(ctx, "missing-todo"); err != nil || len(rows) != 0 {
		t.Fatalf("started plans for todo: rows=%d err=%v", len(rows), err)
	}
	if rows, err := d.TaskPlansQueuedForTodo(ctx, "missing-todo"); err != nil || len(rows) != 0 {
		t.Fatalf("queued plan for todo: rows=%d err=%v", len(rows), err)
	}
	if rows, err := d.TaskPlansQueuedForTodos(ctx, []string{"missing-todo"}); err != nil || len(rows) != 0 {
		t.Fatalf("queued plans for todos: rows=%d err=%v", len(rows), err)
	}
	if rows, err := d.TaskPlansForAutomaticRelease(ctx, "missing-conversation"); err != nil || len(rows) != 0 {
		t.Fatalf("automatic-release plans: rows=%d err=%v", len(rows), err)
	}
}
