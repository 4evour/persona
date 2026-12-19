package db

import (
	"context"
	"time"
)

// ModelUsageBatchWindow is how long the first concurrent model-usage writer waits so calls finishing in the same
// burst share one upsert. Analytics counters are best-effort and the delay is invisible to model calls: callers that
// arrive while a flush is running only enqueue their delta and return.
const ModelUsageBatchWindow = time.Second

// ModelCallWriter is the single-call model-usage store used by the fallback path.
type ModelCallWriter interface {
	AddModelCall(ctx context.Context, at time.Time, c ModelCall) error
}

type batchedModelCallWriter interface {
	AddModelCallBatched(ctx context.Context, at time.Time, c ModelCall) error
}

// AddModelCallBatched uses the database's in-process coalescing when available and otherwise preserves the direct
// single-call write (test stores and older implementations).
func AddModelCallBatched(ctx context.Context, store ModelCallWriter, at time.Time, c ModelCall) error {
	if batcher, ok := store.(batchedModelCallWriter); ok {
		return batcher.AddModelCallBatched(ctx, at, c)
	}
	return store.AddModelCall(ctx, at, c)
}

// AddModelCallBatched enqueues one finished call. Exactly one caller runs the flush loop at a time; later callers
// return after enqueueing, and calls arriving during the database write are flushed by the same loop next round.
func (d *DB) AddModelCallBatched(ctx context.Context, at time.Time, c ModelCall) error {
	failures := int64(0)
	if c.Failed {
		failures = 1
	}
	d.modelUsageMu.Lock()
	d.modelUsagePending = append(d.modelUsagePending, ModelUsageDelta{
		At: at, Purpose: c.Purpose, Route: c.Route, Provider: c.Provider, Model: c.Model,
		Calls: 1, Failures: failures, InputTokens: c.InputTokens, OutputTokens: c.OutputTokens,
		CacheReadInputTokens: c.CacheReadInputTokens, CacheCreationInputTokens: c.CacheCreationInputTokens,
	})
	if d.modelUsageFlushing {
		d.modelUsageMu.Unlock()
		return nil
	}
	d.modelUsageFlushing = true
	d.modelUsageMu.Unlock()

	var firstErr error
	for {
		timer := time.NewTimer(ModelUsageBatchWindow)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			d.modelUsageMu.Lock()
			d.modelUsageFlushing = false
			d.modelUsageMu.Unlock()
			return ctx.Err()
		}
		rows := d.takeModelUsagePending()
		if len(rows) > 0 {
			if err := d.AddModelUsage(ctx, rows); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		d.modelUsageMu.Lock()
		if len(d.modelUsagePending) == 0 {
			d.modelUsageFlushing = false
			d.modelUsageMu.Unlock()
			return firstErr
		}
		d.modelUsageMu.Unlock()
	}
}

func (d *DB) takeModelUsagePending() []ModelUsageDelta {
	d.modelUsageMu.Lock()
	defer d.modelUsageMu.Unlock()
	rows := d.modelUsagePending
	d.modelUsagePending = nil
	return rows
}
