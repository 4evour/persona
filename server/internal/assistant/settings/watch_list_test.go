package settings

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

type watchListMemStore struct {
	mu   sync.Mutex
	rows map[string]json.RawMessage
}

func newWatchListMemStore() *watchListMemStore {
	return &watchListMemStore{rows: map[string]json.RawMessage{}}
}

func (m *watchListMemStore) Setting(_ context.Context, key string, out any) (bool, error) {
	m.mu.Lock()
	raw, ok := m.rows[key]
	m.mu.Unlock()
	if !ok {
		return false, nil
	}
	return true, json.Unmarshal(raw, out)
}

func (m *watchListMemStore) PutSetting(_ context.Context, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.rows[key] = raw
	m.mu.Unlock()
	return nil
}

func (m *watchListMemStore) UpdateSetting(_ context.Context, key string, edit func(json.RawMessage) (json.RawMessage, error)) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next, err := edit(m.rows[key])
	if err != nil {
		return nil, err
	}
	if next != nil {
		m.rows[key] = append(json.RawMessage(nil), next...)
	}
	return m.rows[key], nil
}

func TestRecordingWatchListCatalogAndLocalization(t *testing.T) {
	entry := ManagerEntry(RecordingWatchListKey, []string{"get", "set"})
	if entry.Key != "recording.watch_list" || entry.Title == "" || entry.About == "" || entry.Value == "" {
		t.Fatalf("incomplete catalog entry: %+v", entry)
	}
	if !strings.Contains(strings.ToLower(entry.About), "empty") {
		t.Fatalf("catalog About must note empty default: %q", entry.About)
	}
	if RecordingWatchListKey != recordingwire.WatchListSettingKey {
		t.Fatalf("RecordingWatchListKey = %q, want %q", RecordingWatchListKey, recordingwire.WatchListSettingKey)
	}
	titleKey := CardTitleKeys[RecordingWatchListKey]
	if titleKey != "title_recording_watch_list" {
		t.Fatalf("CardTitleKeys[%q] = %q, want title_recording_watch_list", RecordingWatchListKey, titleKey)
	}
	for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		got := i18n.T(lang, "assistant-settings_tool."+titleKey)
		if got == "" || strings.Contains(got, titleKey) {
			t.Fatalf("missing i18n title for lang=%q: %q", lang, got)
		}
	}
}

func TestWatchListCurrentAndPrepareValidationAndConcurrency(t *testing.T) {
	ctx := context.Background()

	// Nil store reads default empty list and refuses writes cleanly.
	if got, err := CurrentWatchList(ctx, nil); err != nil || got != "[]" {
		t.Fatalf("nil store CurrentWatchList = (%q, %v), want ([], nil)", got, err)
	}
	if _, _, _, err := PrepareWatchList(ctx, func() WatchListStore { return nil }, json.RawMessage(`["IndexService"]`)); err == nil {
		t.Fatal("expected error when store is nil")
	}

	st := newWatchListMemStore()
	if got, err := CurrentWatchList(ctx, st); err != nil || got != "[]" {
		t.Fatalf("initial CurrentWatchList = (%q, %v), want ([], nil)", got, err)
	}

	// Reject malformed inputs.
	for _, bad := range []string{
		`null`,
		`"IndexService"`,
		`123`,
		`{"terms":["IndexService"]}`,
		`[123]`,
		`[null]`,
		`[true]`,
		`["IndexService"] trailing`,
	} {
		if _, _, _, err := PrepareWatchList(ctx, func() WatchListStore { return st }, json.RawMessage(bad)); err == nil {
			t.Fatalf("expected validation error for %s", bad)
		}
	}

	// Unchanged empty list is a no-op (apply == nil).
	before, after, apply, err := PrepareWatchList(ctx, func() WatchListStore { return st }, json.RawMessage(`[]`))
	if err != nil || before != "[]" || after != "[]" || apply != nil {
		t.Fatalf("no-op empty = (%q, %q, %v, %v)", before, after, apply != nil, err)
	}

	// Normalization trims and deduplicates case-insensitively while deferring write until apply.
	before, after, apply, err = PrepareWatchList(ctx, func() WatchListStore { return st }, json.RawMessage(`[" IndexService ", "indexservice", "", "BillingAPI"]`))
	if err != nil || before != "[]" || after != `["IndexService","BillingAPI"]` || apply == nil {
		t.Fatalf("prepare = (%q, %q, apply=%v, err=%v)", before, after, apply != nil, err)
	}
	if got, _ := CurrentWatchList(ctx, st); got != "[]" {
		t.Fatalf("wrote before apply: %q", got)
	}

	// Concurrent edit via shared storage invalidates the stale proposal with approvalops.ErrStale.
	if err := st.PutSetting(ctx, RecordingWatchListKey, recordingwire.MeetingWatchList{Terms: []string{"SearchProxy"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := apply(ctx); !errors.Is(err, approvalops.ErrStale) {
		t.Fatalf("expected approvalops.ErrStale after concurrent update, got %v", err)
	}

	// Fresh proposal applies cleanly to the shared recordingwire.MeetingWatchList row.
	before, after, apply, err = PrepareWatchList(ctx, func() WatchListStore { return st }, json.RawMessage(`["IndexService"]`))
	if err != nil || before != `["SearchProxy"]` || after != `["IndexService"]` || apply == nil {
		t.Fatalf("fresh prepare = (%q, %q, apply=%v, err=%v)", before, after, apply != nil, err)
	}
	out, err := apply(ctx)
	if err != nil || out != `["IndexService"]` {
		t.Fatalf("apply = (%q, %v)", out, err)
	}
	var stored recordingwire.MeetingWatchList
	ok, err := st.Setting(ctx, RecordingWatchListKey, &stored)
	if err != nil || !ok || len(stored.Terms) != 1 || stored.Terms[0] != "IndexService" {
		t.Fatalf("shared storage row = (ok=%v, %+v, err=%v)", ok, stored, err)
	}
}
