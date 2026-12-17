package extension

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
)

func TestMeetingLiveEventRequiresKBReadGrantAndConsent(t *testing.T) {
	if !EventTopics["meeting.live"] {
		t.Fatal("meeting.live missing from EventTopics")
	}
	if !slices.Equal(EventScopes["meeting.live"], []string{ScopeKBRead}) {
		t.Fatalf("EventScopes[meeting.live] = %v, want [%s]", EventScopes["meeting.live"], ScopeKBRead)
	}

	r := NewRegistry(t.TempDir(), nil, nil, 1)
	for _, tc := range []struct {
		id        string
		grant     Permissions
		subscribe string
	}{
		{"kb-reader", Permissions{Hub: []string{ScopeKBRead}}, `"meeting.live"`},
		{"kb-writer-only", Permissions{Hub: []string{ScopeKBWrite}}, `"meeting.live"`},
		{"inbox-only", Permissions{Hub: []string{ScopeInboxRead}}, `"meeting.live"`},
		{"declared-not-granted", Permissions{}, `"meeting.live"`},
		{"legacy", Permissions{HubAPI: true}, `"meeting.live"`},
		{"other-topic", Permissions{Hub: []string{ScopeKBRead}}, `"kb.changed"`},
	} {
		m := &Manifest{
			ID:          tc.id,
			Version:     "1.0.0",
			Permissions: Permissions{Hub: []string{ScopeKBRead}},
			Contributes: map[string]json.RawMessage{
				"events": json.RawMessage(`[{"id":"live","subscribe":[` + tc.subscribe + `]}]`),
			},
		}
		if err := r.AddBuiltin(m, t.TempDir(), true); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		r.extensions[tc.id].Record.Granted = tc.grant
		r.mu.Unlock()
	}

	want := []string{"kb-reader", "legacy"}
	if got := r.EventSubscribers("meeting.live", EventScopes["meeting.live"]); !reflect.DeepEqual(got, want) {
		t.Fatalf("meeting.live subscribers = %v, want %v", got, want)
	}

	before, err := Parse(with(t, func(m map[string]any) {
		m["activation_events"] = []any{"on_startup"}
		m["permissions"] = map[string]any{"hub": []any{"kb.read"}}
		m["contributes"] = map[string]any{"events": []any{map[string]any{"id": "live", "subscribe": []any{"kb.changed"}}}}
	}))
	if err != nil {
		t.Fatal(err)
	}
	after, err := Parse(with(t, func(m map[string]any) {
		m["activation_events"] = []any{"on_startup"}
		m["permissions"] = map[string]any{"hub": []any{"kb.read"}}
		m["contributes"] = map[string]any{"events": []any{map[string]any{"id": "live", "subscribe": []any{"kb.changed", "meeting.live"}}}}
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		b, _ := json.Marshal(AddedIn(lang, before, after))
		wantText := permissionText(lang, "event_meeting_live")
		if strings.HasPrefix(wantText, "extension-permissions.") {
			t.Fatalf("missing translation for event_meeting_live in %s", lang)
		}
		if !strings.Contains(string(b), wantText) {
			t.Fatalf("%s upgrade diff missing meeting.live consent line %q: %s", lang, wantText, b)
		}
	}
}
