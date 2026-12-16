package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/knowledge"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

type watchListTestHub struct {
	*fleetTestHub
}

func (h *watchListTestHub) Hello(ctx context.Context) (assistant.Hello, error) {
	out, err := h.fleetTestHub.Hello(ctx)
	out.Owner = "Alice"
	out.KB = &assistant.KBSettings{}
	return out, err
}

func TestRecordingWatchListSettingsPathDrivesMeetingMentions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	hub := &watchListTestHub{fleetTestHub: newFleetTestHub(false, assistant.Device{ID: "server", Name: "Server", Online: true})}
	store := newFleetTestStore()
	svc := assistant.New(assistant.Options{
		Hub:   hub,
		Store: func() assistant.Store { return store },
		KB:    &knowledge.Options{Dir: t.TempDir()},
		Logf:  t.Logf,
	})
	capPort := svc.RecordingCapture()
	if capPort == nil {
		t.Fatal("expected built-in recording module capture port")
	}

	const key = settings.RecordingWatchListKey
	const recID = "00000000-0000-4000-8000-000000000101"

	// 1. Discoverable in persona_settings list with category "recording" and default [].
	listArgs, _ := json.Marshal(map[string]any{"action": "list", "query": "watch"})
	listRes := svc.Tool(ctx, assistant.ToolCall{Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: listArgs})
	if listRes.IsError || !strings.Contains(toolText(listRes), key) || !strings.Contains(toolText(listRes), "[recording]") {
		t.Fatalf("persona_settings list = err:%v %q", listRes.IsError, toolText(listRes))
	}

	getArgs, _ := json.Marshal(map[string]any{"action": "get", "key": key})
	getRes := svc.Tool(ctx, assistant.ToolCall{Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: getArgs})
	if getRes.IsError || toolText(getRes) != "[]" {
		t.Fatalf("initial persona_settings get = err:%v %q, want []", getRes.IsError, toolText(getRes))
	}

	// Helper to set recording.watch_list through persona_settings and approve the owner confirmation card.
	setWatchListViaTool := func(terms []string) {
		t.Helper()
		setArgs, _ := json.Marshal(map[string]any{"action": "set", "key": key, "value": terms})
		done := make(chan proto.ToolResult, 1)
		go func() {
			done <- svc.Tool(ctx, assistant.ToolCall{Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: setArgs})
		}()
		select {
		case card := <-hub.cards:
			yes := true
			raw, _ := json.Marshal(proto.Resolution{Allow: &yes})
			if _, err := svc.Action(ctx, assistant.Action{Op: "answer", InteractionID: card.ID, Answer: raw}); err != nil {
				t.Fatalf("approve card: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for persona_settings confirmation card")
		}
		select {
		case res := <-done:
			if res.IsError {
				t.Fatalf("persona_settings set(%v) failed: %s", terms, toolText(res))
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for persona_settings set result")
		}
	}

	readMentions := func(id string) []recordingwire.LiveMention {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/"+id+"/mentions", nil)
		req.Header.Set("X-Persona-Role", "full")
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET mentions status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Mentions []recordingwire.LiveMention `json:"mentions"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode mentions: %v", err)
		}
		return out.Mentions
	}

	// 2. Start a live meeting recording; before configuring recording.watch_list, "IndexService" does not match.
	if _, err := capPort.Put(ctx, recID, recordingwire.RecordingUpload{
		Revision:   1,
		Device:     "lark",
		StartedAt:  time.Now().UTC(),
		Kind:       "meeting",
		Attendance: "listener",
		Title:      "Service Sync",
	}); err != nil {
		t.Fatalf("Capture.Put: %v", err)
	}
	nextPos, err := capPort.AppendLive(ctx, recID, 0, []recordingwire.LiveSegment{
		{Start: 1, End: 4, Text: "Bob: IndexService latency is steady right now."},
	})
	if err != nil {
		t.Fatalf("AppendLive(0): %v", err)
	}
	if mentions := readMentions(recID); len(mentions) != 0 {
		t.Fatalf("expected 0 mentions before setting watch list, got %+v", mentions)
	}

	// 3. Set recording.watch_list to ["IndexService"] via persona_settings -> shared HTTP API and live mention matcher both update.
	setWatchListViaTool([]string{"IndexService"})

	getRes = svc.Tool(ctx, assistant.ToolCall{Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: getArgs})
	if getRes.IsError || toolText(getRes) != `["IndexService"]` {
		t.Fatalf("persona_settings get after set = err:%v %q", getRes.IsError, toolText(getRes))
	}
	httpGet := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/watch-list", nil)
	httpGet.Header.Set("X-Persona-Role", "full")
	httpRec := httptest.NewRecorder()
	svc.ServeHTTP(httpRec, httpGet)
	if httpRec.Code != http.StatusOK || !strings.Contains(httpRec.Body.String(), `"IndexService"`) {
		t.Fatalf("GET /api/v1/recordings/watch-list = %d %s", httpRec.Code, httpRec.Body.String())
	}

	if _, err := capPort.AppendLive(ctx, recID, nextPos, []recordingwire.LiveSegment{
		{Start: 5, End: 9, Text: "Bob: IndexService p99 jumped after the rollout."},
	}); err != nil {
		t.Fatalf("AppendLive(1): %v", err)
	}
	mentions := readMentions(recID)
	if len(mentions) != 1 || mentions[0].Kind != recordingwire.MentionWatchTerm || mentions[0].Matched != "IndexService" {
		t.Fatalf("expected watch_term mention for IndexService after persona_settings set, got %+v", mentions)
	}

	// 4. Updating via PUT /api/v1/recordings/watch-list shares the same storage: persona_settings get and meeting_mentions both see ["BillingAPI"].
	httpPut := httptest.NewRequest(http.MethodPut, "/api/v1/recordings/watch-list", strings.NewReader(`{"terms":["BillingAPI"]}`))
	httpPut.Header.Set("X-Persona-Role", "full")
	httpRec = httptest.NewRecorder()
	svc.ServeHTTP(httpRec, httpPut)
	if httpRec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/recordings/watch-list = %d %s", httpRec.Code, httpRec.Body.String())
	}
	getRes = svc.Tool(ctx, assistant.ToolCall{Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: getArgs})
	if getRes.IsError || toolText(getRes) != `["BillingAPI"]` {
		t.Fatalf("persona_settings get after HTTP PUT = err:%v %q", getRes.IsError, toolText(getRes))
	}

	const recID2 = "00000000-0000-4000-8000-000000000102"
	if _, err := capPort.Put(ctx, recID2, recordingwire.RecordingUpload{
		Revision:   1,
		Device:     "lark",
		StartedAt:  time.Now().UTC(),
		Kind:       "meeting",
		Attendance: "listener",
		Title:      "Billing Review",
	}); err != nil {
		t.Fatalf("Capture.Put(recID2): %v", err)
	}
	nextPos2, err := capPort.AppendLive(ctx, recID2, 0, []recordingwire.LiveSegment{
		{Start: 1, End: 4, Text: "Bob: IndexService recovered completely."},
	})
	if err != nil {
		t.Fatalf("AppendLive(recID2, 0): %v", err)
	}
	if got := readMentions(recID2); len(got) != 0 {
		t.Fatalf("expected removed term IndexService to no longer match, got %+v", got)
	}
	if _, err := capPort.AppendLive(ctx, recID2, nextPos2, []recordingwire.LiveSegment{
		{Start: 5, End: 9, Text: "Bob: BillingAPI is returning 502s."},
	}); err != nil {
		t.Fatalf("AppendLive(recID2, 1): %v", err)
	}
	mentions2 := readMentions(recID2)
	if len(mentions2) != 1 || mentions2[0].Kind != recordingwire.MentionWatchTerm || mentions2[0].Matched != "BillingAPI" {
		t.Fatalf("expected watch_term mention for BillingAPI, got %+v", mentions2)
	}

	// 5. Clearing via persona_settings restores empty [].
	setWatchListViaTool([]string{})
	getRes = svc.Tool(ctx, assistant.ToolCall{Name: "persona_settings", MachineID: "server", SessionID: "main-1", Arguments: getArgs})
	if getRes.IsError || toolText(getRes) != "[]" {
		t.Fatalf("persona_settings get after clear = err:%v %q", getRes.IsError, toolText(getRes))
	}
}
