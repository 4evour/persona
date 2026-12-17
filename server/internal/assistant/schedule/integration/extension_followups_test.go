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
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/proto"
)

type followupTestStore struct {
	*platformtest.MemStore
	mu     sync.Mutex
	tracks []db.Track
	spaces map[string]string
	feeds  map[string][]string
}

func newFollowupTestStore() *followupTestStore {
	return &followupTestStore{
		MemStore: &platformtest.MemStore{},
		spaces:   map[string]string{},
		feeds:    map[string][]string{},
	}
}

func (st *followupTestStore) Tracks(context.Context) ([]db.Track, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return slices.Clone(st.tracks), nil
}

func (st *followupTestStore) TrackKinds(context.Context) ([]db.TrackKind, error) { return nil, nil }

func (st *followupTestStore) ConversationSpaces(_ context.Context, sessions []string) (map[string]string, error) {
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

func (st *followupTestStore) NoteConversationSpaces(_ context.Context, rows []db.ConversationSpace) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, r := range rows {
		st.spaces[r.SessionID] = r.Space
	}
	return nil
}

func (st *followupTestStore) FeedConversations(_ context.Context, refs, _ []string) (map[string][]string, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := map[string][]string{}
	for _, ref := range refs {
		if convs := st.feeds[ref]; len(convs) > 0 {
			out[ref] = slices.Clone(convs)
		}
	}
	return out, nil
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

func TestFollowupsExtensionNarrowViewAndFiltering(t *testing.T) {
	ctx := t.Context()
	st := newFollowupTestStore()
	st.tracks = []db.Track{
		{Slug: "qa-hidden", Kind: "orchestration", Title: "Hidden", Template: "space", DefaultCategories: []string{"health"}},
		{Slug: "qa-visible", Kind: "orchestration", Title: "Visible", Template: "space"},
	}
	st.spaces["main-1"] = ""
	st.spaces["health-conv-1"] = identity.SpaceHealth
	st.spaces["hidden-conv-1"] = "qa-hidden"

	if err := st.PutSetting(ctx, "assistant", assistant.Settings{
		MachineID: "server",
		Main:      "main-1",
		Timezone:  "Asia/Shanghai",
	}); err != nil {
		t.Fatal(err)
	}

	svc := assistant.New(assistant.Options{
		Hub:   noopHub{},
		Store: func() assistant.Store { return st },
		Logf:  func(string, ...any) {},
	})

	// Seed one visible to-do (origin main-1) and one hidden to-do (origin health-conv-1) via the real manager.
	createTodo := func(title, origin string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"title": title, "origin": origin})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/todos", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		svc.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("create todo %q: %d %s", title, rec.Code, rec.Body.String())
		}
		var out struct {
			ID   string `json:"id"`
			Todo struct {
				ID string `json:"id"`
			} `json:"todo"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.ID != "" {
			return out.ID
		}
		return out.Todo.ID
	}
	visibleTodoID := createTodo("Public release check", "main-1")
	hiddenTodoID := createTodo("Health blood test", "health-conv-1")
	if visibleTodoID == "" || hiddenTodoID == "" {
		t.Fatalf("empty todo ids: visible=%q hidden=%q", visibleTodoID, hiddenTodoID)
	}
	st.feeds[hiddenTodoID] = []string{"health-conv-1"}

	at := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	tasks := []schedule.Task{
		{
			ID: "fu_plain", Title: "Release notes reminder", Prompt: "SECRET-PLAIN-PROMPT",
			Repeat: "once", At: at, Enabled: true, MachineID: "server", SessionID: "main-1",
			Cwd:      "/home/me/work",
			Delivery: &schedule.TaskDelivery{Channel: "feishu", ChatID: "oc_secret"},
		},
		{
			ID: "fu_health", Title: "HEALTH-TITLE", Prompt: "HEALTH-SECRET-PROMPT",
			Repeat: "once", At: at.Add(time.Minute), Enabled: true,
			Space: identity.SpaceHealth, MachineID: "server", SessionID: "health-conv-1", Cwd: "/home/me/.persona/health",
		},
		{
			ID: "fu_hidden_space", Title: "HIDDEN-SPACE-TITLE", Prompt: "HIDDEN-SPACE-PROMPT",
			Repeat: "once", At: at.Add(2 * time.Minute), Enabled: true,
			Space: "qa-hidden",
		},
		{
			ID: "fu_visible_space", Title: "Public track followup", Prompt: "VISIBLE-SPACE-PROMPT",
			Repeat: "once", At: at.Add(3 * time.Minute), Enabled: true,
			Space: "qa-visible",
		},
		{
			ID: "fu_workout", Title: "WORKOUT-TITLE", Prompt: "WORKOUT-PROMPT",
			Repeat: "once", At: at.Add(4 * time.Minute), Enabled: true,
			WorkoutID: "wk_1",
		},
		{
			ID: "fu_health_cwd", Title: "HEALTH-CWD-TITLE", Prompt: "HEALTH-CWD-PROMPT",
			Repeat: "once", At: at.Add(5 * time.Minute), Enabled: true,
			Cwd: "/home/me/.persona/health/notes",
		},
		{
			ID: "fu_hidden_conv", Title: "HIDDEN-CONV-TITLE", Prompt: "HIDDEN-CONV-PROMPT",
			Repeat: "once", At: at.Add(6 * time.Minute), Enabled: true,
			SessionID: "hidden-conv-1",
		},
		{
			ID: "fu_hidden_todo", Title: "HIDDEN-TODO-TITLE", Prompt: "HIDDEN-TODO-PROMPT",
			Repeat: "once", At: at.Add(7 * time.Minute), Enabled: true,
			TodoID: hiddenTodoID,
		},
		{
			ID: "fu_visible_todo", Title: "Visible todo followup", Prompt: "VISIBLE-TODO-PROMPT",
			Repeat: "once", At: at.Add(8 * time.Minute), Enabled: true,
			TodoID: visibleTodoID,
		},
	}
	if err := st.PutSetting(ctx, "assistant.tasks", tasks); err != nil {
		t.Fatal(err)
	}

	// Extension caller gets only the visible follow-ups in the narrow view.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/assistant/followups", nil)
	req.Header.Set(assistant.RoleHeader, "extension")
	req.Header.Set(assistant.ExtensionHeader, "third-party-ext")
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("extension GET followups: %d %s", rec.Code, rec.Body.String())
	}
	rawBody := rec.Body.String()
	for _, secret := range []string{
		"SECRET-PLAIN-PROMPT", "VISIBLE-SPACE-PROMPT", "VISIBLE-TODO-PROMPT",
		"HEALTH-TITLE", "HEALTH-SECRET-PROMPT", "health-conv-1",
		"HIDDEN-SPACE-TITLE", "HIDDEN-SPACE-PROMPT", "qa-hidden",
		"WORKOUT-TITLE", "HEALTH-CWD-TITLE", "HIDDEN-CONV-TITLE",
		"HIDDEN-TODO-TITLE", hiddenTodoID, visibleTodoID, "oc_secret", "/home/me/work",
	} {
		if strings.Contains(rawBody, secret) {
			t.Errorf("extension followups leaked %q in body: %s", secret, rawBody)
		}
	}

	var extResp struct {
		Followups []map[string]any `json:"followups"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &extResp); err != nil {
		t.Fatal(err)
	}
	wantIDs := []string{"fu_plain", "fu_visible_space", "fu_visible_todo"}
	gotIDs := make([]string, 0, len(extResp.Followups))
	allowedKeys := map[string]bool{"id": true, "title": true, "at": true, "next_run": true, "enabled": true}
	for _, item := range extResp.Followups {
		id, _ := item["id"].(string)
		gotIDs = append(gotIDs, id)
		for k := range item {
			if !allowedKeys[k] {
				t.Errorf("followup %s exposed unexpected field %q in extension view", id, k)
			}
		}
		if item["enabled"] != true || item["at"] == "" || item["next_run"] == "" {
			t.Errorf("followup %s missing expected scheduling fields: %+v", id, item)
		}
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("extension followups ids = %v, want %v (body=%s)", gotIDs, wantIDs, rawBody)
	}

	// Owner / full device still sees all follow-ups with full Task fields.
	fullRec := httptest.NewRecorder()
	fullReq := httptest.NewRequest(http.MethodGet, "/api/v1/assistant/followups", nil)
	fullReq.Header.Set(assistant.RoleHeader, "full")
	svc.ServeHTTP(fullRec, fullReq)
	if fullRec.Code != http.StatusOK {
		t.Fatalf("full GET followups: %d %s", fullRec.Code, fullRec.Body.String())
	}
	for _, must := range []string{"HEALTH-SECRET-PROMPT", "SECRET-PLAIN-PROMPT", "HIDDEN-TODO-TITLE"} {
		if !strings.Contains(fullRec.Body.String(), must) {
			t.Errorf("full caller missing %q", must)
		}
	}
}

// Keep proto imported for signature parity if needed in future test cases.
var _ proto.Session
