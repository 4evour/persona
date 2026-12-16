package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

// StoredSetting pairs a read handler and a deferred-write preparer for a manager-owned settings row.
type StoredSetting interface {
	Get(context.Context) (string, error)
	Prepare(context.Context, json.RawMessage) (before, after string, apply func(context.Context) (string, error), err error)
}

type storedSettingFunc struct {
	get     func(context.Context) (string, error)
	prepare func(context.Context, json.RawMessage) (string, string, func(context.Context) (string, error), error)
}

func (s storedSettingFunc) Get(ctx context.Context) (string, error) { return s.get(ctx) }
func (s storedSettingFunc) Prepare(ctx context.Context, raw json.RawMessage) (string, string, func(context.Context) (string, error), error) {
	return s.prepare(ctx, raw)
}

// NewStoredSetting constructs a StoredSetting from read and prepare callbacks.
func NewStoredSetting(get func(context.Context) (string, error),
	prepare func(context.Context, json.RawMessage) (string, string, func(context.Context) (string, error), error)) StoredSetting {
	return storedSettingFunc{get: get, prepare: prepare}
}

// BindWatchList returns the StoredSetting binding for recording.watch_list.
func BindWatchList(store func() WatchListStore) StoredSetting {
	return NewStoredSetting(
		func(ctx context.Context) (string, error) { return CurrentWatchList(ctx, store()) },
		func(ctx context.Context, raw json.RawMessage) (string, string, func(context.Context) (string, error), error) {
			return PrepareWatchList(ctx, store, raw)
		},
	)
}

// WatchListStore is what the recording.watch_list catalog setting needs of the manager's store.
type WatchListStore interface {
	Setting(context.Context, string, any) (bool, error)
	PutSetting(context.Context, string, any) error
}

func readWatchList(ctx context.Context, st WatchListStore) ([]string, error) {
	if st == nil {
		return []string{}, nil
	}
	var stored recordingwire.MeetingWatchList
	ok, err := st.Setting(ctx, RecordingWatchListKey, &stored)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []string{}, nil
	}
	return normalizeWatchListTerms(stored.Terms), nil
}

func normalizeWatchListTerms(terms []string) []string {
	clean := recordingwire.NormalizeWatchTerms(terms)
	if clean == nil {
		return []string{}
	}
	return clean
}

// parseWatchListValue validates a JSON array of strings (rejecting null, non-arrays, non-string items, and trailing data).
func parseWatchListValue(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New(`value must be a JSON array of strings, e.g. ["IndexService"]`)
	}
	var rawItems []json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&rawItems); err != nil {
		return nil, errors.New(`value must be a JSON array of strings, e.g. ["IndexService"]`)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New(`value must be a JSON array of strings, e.g. ["IndexService"]`)
	}
	terms := make([]string, 0, len(rawItems))
	for _, item := range rawItems {
		itemTrimmed := bytes.TrimSpace(item)
		if len(itemTrimmed) == 0 || itemTrimmed[0] != '"' {
			return nil, errors.New(`each entry in recording.watch_list must be a string`)
		}
		var s string
		if err := json.Unmarshal(itemTrimmed, &s); err != nil {
			return nil, errors.New(`each entry in recording.watch_list must be a string`)
		}
		terms = append(terms, s)
	}
	return normalizeWatchListTerms(terms), nil
}

// CurrentWatchList reads the same recording.watch_list storage row used by live meeting mention matching and the
// /api/v1/recordings/watch-list route, returning a JSON array of strings (default []).
func CurrentWatchList(ctx context.Context, st WatchListStore) (string, error) {
	terms, err := readWatchList(ctx, st)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(terms)
	return string(b), err
}

// PrepareWatchList validates a proposed recording.watch_list change and defers the atomic write until approval.
// Rechecks the previous list under the store lock so a concurrent PUT /api/v1/recordings/watch-list cannot be lost.
func PrepareWatchList(ctx context.Context, store func() WatchListStore, raw json.RawMessage) (before, after string, apply func(context.Context) (string, error), err error) {
	next, err := parseWatchListValue(raw)
	if err != nil {
		return "", "", nil, err
	}
	st := store()
	if st == nil {
		return "", "", nil, errors.New("no database on this hub")
	}
	old, err := readWatchList(ctx, st)
	if err != nil {
		return "", "", nil, err
	}
	a, err := json.Marshal(old)
	if err != nil {
		return "", "", nil, err
	}
	b, err := json.Marshal(next)
	if err != nil {
		return "", "", nil, err
	}
	if slices.Equal(old, next) {
		return string(a), string(b), nil, nil
	}
	payload, err := json.Marshal(recordingwire.MeetingWatchList{Terms: next})
	if err != nil {
		return "", "", nil, err
	}
	return string(a), string(b), func(ctx context.Context) (string, error) {
		updater, ok := store().(interface {
			UpdateSetting(context.Context, string, func(json.RawMessage) (json.RawMessage, error)) (json.RawMessage, error)
		})
		if !ok {
			return "", fmt.Errorf("%w: recording.watch_list changes require an atomic settings store", approvalops.ErrNotApplied)
		}
		_, err := updater.UpdateSetting(ctx, RecordingWatchListKey, func(curRaw json.RawMessage) (json.RawMessage, error) {
			var cur recordingwire.MeetingWatchList
			if len(bytes.TrimSpace(curRaw)) > 0 {
				if err := json.Unmarshal(curRaw, &cur); err != nil {
					return nil, err
				}
			}
			if !slices.Equal(normalizeWatchListTerms(cur.Terms), old) {
				return nil, fmt.Errorf("%w: recording.watch_list changed during approval; nothing was written, read it again", approvalops.ErrStale)
			}
			return payload, nil
		})
		if err != nil {
			return "", err
		}
		return string(b), nil
	}, nil
}
