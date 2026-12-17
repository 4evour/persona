package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/identity"
)

type callTestStore struct {
	*platformtest.MemStore
	mu     sync.Mutex
	calls  map[string]db.UrgentCall
	tracks []db.Track
	spaces map[string]string
}

func newCallTestStore() *callTestStore {
	return &callTestStore{
		MemStore: &platformtest.MemStore{},
		calls:    map[string]db.UrgentCall{},
		spaces:   map[string]string{},
	}
}

func (st *callTestStore) InsertUrgentCall(_ context.Context, c db.UrgentCall) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.calls[c.ID] = c
	return nil
}

func (st *callTestStore) UrgentCall(_ context.Context, id string) (db.UrgentCall, bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, ok := st.calls[id]
	return c, ok, nil
}

func (st *callTestStore) UrgentCallsSince(_ context.Context, since time.Time) ([]db.UrgentCall, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []db.UrgentCall
	for _, c := range st.calls {
		if !c.CreatedAt.Before(since) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (st *callTestStore) UrgentCallsDue(context.Context, time.Time) ([]db.UrgentCall, time.Time, error) {
	return nil, time.Time{}, nil
}

func (st *callTestStore) UpdateUrgentCall(_ context.Context, c db.UrgentCall) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, ok := st.calls[c.ID]; !ok {
		return false, nil
	}
	st.calls[c.ID] = c
	return true, nil
}

func (st *callTestStore) Tracks(context.Context) ([]db.Track, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return slices.Clone(st.tracks), nil
}

func (st *callTestStore) TrackKinds(context.Context) ([]db.TrackKind, error) { return nil, nil }

func (st *callTestStore) ConversationSpaces(_ context.Context, sessions []string) (map[string]string, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := map[string]string{}
	for _, id := range sessions {
		if sp, ok := st.spaces[id]; ok {
			out[id] = sp
		}
	}
	return out, nil
}

func (st *callTestStore) NoteConversationSpaces(_ context.Context, rows []db.ConversationSpace) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, r := range rows {
		st.spaces[r.SessionID] = r.Space
	}
	return nil
}

type noopHub struct{}

func (noopHub) Hello(context.Context) (assistantwire.Hello, error) {
	return assistantwire.Hello{}, nil
}
func (noopHub) DeviceCall(context.Context, assistantwire.DeviceCall) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (noopHub) CredentialRevoked(context.Context, string) (bool, error) { return false, nil }
func (noopHub) AppCall(context.Context, assistantwire.AppCall) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (noopHub) NotifyRequest(context.Context, assistantwire.NotifyRequest) (assistantwire.NotifyResult, error) {
	return assistantwire.NotifyResult{OK: true}, nil
}
func (noopHub) Broadcast(context.Context, assistantwire.Broadcast) {}
func (noopHub) Snapshot(context.Context, assistantwire.Snapshot) (assistantwire.SnapshotResult, error) {
	return assistantwire.SnapshotResult{}, nil
}
func (noopHub) InboxChanged(context.Context, assistantwire.InboxChanged) {}
func (noopHub) Tell(string, any) error                                   { return nil }

func TestGetUrgentCallExtensionNarrowViewAndPrivacy(t *testing.T) {
	ctx := t.Context()
	st := newCallTestStore()
	st.tracks = []db.Track{
		{Slug: "qa-hidden", Kind: "orchestration", Title: "Hidden", Template: "space", DefaultCategories: []string{"health"}},
	}
	st.spaces["health-conv-1"] = identity.SpaceHealth
	st.spaces["hidden-conv-1"] = "qa-hidden"

	if err := st.PutSetting(ctx, "assistant", assistant.Settings{
		MachineID: "server",
		Main:      "main-1",
		Timezone:  "Asia/Shanghai",
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	mainCall := db.UrgentCall{
		ID:            "call_ext_main",
		MachineID:     "server",
		Conversation:  "main-1",
		Matter:        "deploy-alert",
		Title:         "Production deploy alert",
		Body:          "Canary error rate spiked",
		Why:           "rule",
		RuleID:        "rule_secret_1",
		RuleText:      "SECRET-RULE-TEXT-NEVER-EXPOSE",
		Happening:     "Error rate above 5%",
		OwnerQuote:    "SECRET-OWNER-QUOTE-NEVER-EXPOSE",
		InteractionID: "ix_internal_99",
		State:         "answered",
		Attempt:       1,
		CreatedAt:     now,
		RangAt:        &now,
		AnsweredAt:    &now,
		Seconds:       42,
		Outcome:       "SECRET-OUTCOME-TEXT",
		Transcript:    "SECRET-TRANSCRIPT-MY-PIN-4321",
	}
	healthCall := mainCall
	healthCall.ID = "call_ext_health"
	healthCall.Conversation = "health-conv-1"
	hiddenCall := mainCall
	hiddenCall.ID = "call_ext_hidden"
	hiddenCall.Conversation = "hidden-conv-1"

	for _, c := range []db.UrgentCall{mainCall, healthCall, hiddenCall} {
		if err := st.InsertUrgentCall(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	svc := assistant.New(assistant.Options{
		Hub:   noopHub{},
		Store: func() assistant.Store { return st },
		Logf:  func(string, ...any) {},
	})

	do := func(role, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if role != "" {
			req.Header.Set(assistant.RoleHeader, role)
		}
		if role == "extension" {
			req.Header.Set(assistant.ExtensionHeader, "voice")
		}
		svc.ServeHTTP(rec, req)
		return rec
	}

	// 1. Extension reads main call: 200 with ONLY outbound_call.go fields, never transcript/owner_quote/rule_text.
	rec := do("extension", "/api/v1/assistant/calls/call_ext_main")
	if rec.Code != http.StatusOK {
		t.Fatalf("extension GET call: %d %s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	for _, secret := range []string{
		"SECRET-TRANSCRIPT-MY-PIN-4321",
		"SECRET-OWNER-QUOTE-NEVER-EXPOSE",
		"SECRET-RULE-TEXT-NEVER-EXPOSE",
		"rule_secret_1",
		"SECRET-OUTCOME-TEXT",
		"ix_internal_99",
		`"transcript"`,
		`"owner_quote"`,
		`"rule_text"`,
		`"rule_id"`,
		`"rule"`,
	} {
		if strings.Contains(raw, secret) {
			t.Errorf("extension call view leaked %q in body: %s", secret, raw)
		}
	}
	var top map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		t.Fatal(err)
	}
	allowedTop := map[string]bool{
		"title": true, "happening": true, "body": true, "state": true,
		"conversation_id": true, "answered_at": true, "context_packet": true,
	}
	for k := range top {
		if !allowedTop[k] {
			t.Errorf("extension call view exposed unexpected top-level field %q", k)
		}
	}
	if top["state"] != "answered" || top["conversation_id"] != "main-1" || top["answered_at"] == "" {
		t.Fatalf("extension call view missing verification fields: %+v", top)
	}
	pkt, ok := top["context_packet"].(map[string]any)
	if !ok {
		t.Fatalf("extension call view missing context_packet: %+v", top)
	}
	allowedPkt := map[string]bool{
		"call_id": true, "purpose": true, "title": true, "opening_line": true,
		"reason": true, "body": true, "severity": true,
	}
	for k := range pkt {
		if !allowedPkt[k] {
			t.Errorf("extension context_packet exposed unexpected field %q", k)
		}
	}

	// 2. Calls in health or hidden spaces answer 404 to extensions.
	for _, id := range []string{"call_ext_health", "call_ext_hidden"} {
		r := do("extension", "/api/v1/assistant/calls/"+id)
		if r.Code != http.StatusNotFound {
			t.Errorf("extension GET %s: %d %s, want 404", id, r.Code, r.Body.String())
		}
	}

	// 3. Non-full, non-extension roles still get 403 urgent_call_read_only.
	for _, role := range []string{"read", "answer", "scoped"} {
		r := do(role, "/api/v1/assistant/calls/call_ext_main")
		if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), "urgent_call_read_only") {
			t.Errorf("role=%q GET call: %d %s, want 403 urgent_call_read_only", role, r.Code, r.Body.String())
		}
	}

	// 4. Owner / full device still reads full view including transcript and rule.
	for _, role := range []string{"", "full"} {
		r := do(role, "/api/v1/assistant/calls/call_ext_main")
		if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "SECRET-TRANSCRIPT-MY-PIN-4321") ||
			!strings.Contains(r.Body.String(), "SECRET-RULE-TEXT-NEVER-EXPOSE") {
			t.Errorf("role=%q GET call: %d %s, want full view", role, r.Code, r.Body.String())
		}
	}
}
