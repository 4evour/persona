package recording

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/kbwire"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

func TestMatchMentionNamesAliasesWatchListAndBoundaries(t *testing.T) {
	owners := []string{"Alice", "Al", "小爱"}
	watch := []string{"IndexService", "流量网关"}

	cases := []struct {
		name     string
		speaker  string
		text     string
		wantOK   bool
		wantKind recordingwire.MentionKind
		wantTerm string
	}{
		{"owner passing mention", "Bob", "We should sync with Alice tomorrow.", true, recordingwire.MentionOwnerName, "Alice"},
		{"owner direct question EN", "Bob", "Alice, can you check the latency spike?", true, recordingwire.MentionOwnerQuestion, "Alice"},
		{"owner direct question ZH", "Bob", "小爱你怎么看这个扩容方案？", true, recordingwire.MentionOwnerQuestion, "小爱"},
		{"owner alias word boundary hit", "Bob", "Let's ask Al about the rollout.", true, recordingwire.MentionOwnerName, "Al"},
		{"owner alias substring ignored", "Bob", "We also need to check alerts.", false, "", ""},
		{"watch list service EN", "Bob", "IndexService p99 jumped after the deploy.", true, recordingwire.MentionWatchTerm, "IndexService"},
		{"watch list case insensitive", "Bob", "Check indexservice dashboards.", true, recordingwire.MentionWatchTerm, "IndexService"},
		{"watch list substring ignored", "Bob", "IndexServicesFoo is separate.", false, "", ""},
		{"watch list CJK", "Bob", "流量网关刚触发了限流告警", true, recordingwire.MentionWatchTerm, "流量网关"},
		{"self speaker ignored", "Alice", "I am checking IndexService right now.", false, "", ""},
		{"bot speaker ignored", "Persona", "Alice asked me to share an update on IndexService.", false, "", ""},
		{"unrelated chatter", "Bob", "Let's move to the next agenda item.", false, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, term, ok := matchMention(tc.text, tc.speaker, owners, watch)
			if ok != tc.wantOK || kind != tc.wantKind || term != tc.wantTerm {
				t.Fatalf("matchMention(%q, %q) = (%q, %q, %v), want (%q, %q, %v)",
					tc.text, tc.speaker, kind, term, ok, tc.wantKind, tc.wantTerm, tc.wantOK)
			}
		})
	}
}

func TestMentionAlertBeforeAfterCaptionsPathActionsAndLiveTool(t *testing.T) {
	m := newMeetingFixture(t)
	m.s.mu.Lock()
	m.s.set.OwnerName = "Alice"
	m.s.mu.Unlock()

	_ = m.s.PutSetting(context.Background(), assistantSettingKey, map[string]any{
		"owner_aliases": []string{"Ali"},
	})
	if _, err := m.s.SetWatchList(context.Background(), []string{" IndexService ", "indexservice", "BillingAPI"}); err != nil {
		t.Fatalf("SetWatchList: %v", err)
	}
	wl := m.s.WatchList(context.Background())
	if len(wl.Terms) != 2 || wl.Terms[0] != "IndexService" || wl.Terms[1] != "BillingAPI" {
		t.Fatalf("unexpected normalized watch list: %+v", wl)
	}

	// Inject a fake timer hook via Host.FeedClock so we test the real 30 s after-window deterministically
	// with zero wall-clock waiting.
	var timerMu sync.Mutex
	var mentionAfterDur time.Duration
	var mentionAfterFn func()
	m.s.mu.Lock()
	m.s.after = func(d time.Duration, fn func()) func() bool {
		if d == defaultMentionAfterWindow {
			timerMu.Lock()
			mentionAfterDur = d
			mentionAfterFn = fn
			timerMu.Unlock()
			return func() bool { return true }
		}
		return time.AfterFunc(d, fn).Stop
	}
	m.s.mu.Unlock()

	var handlerMu sync.Mutex
	handledCh := make(chan recordingwire.LiveMention, 2)
	var relayReqs []recordingwire.CaptureRelayRequest
	capPort := m.s.Capture()
	reg, ok := capPort.(recordingwire.CaptureProxyRegistrar)
	if !ok {
		t.Fatal("capturePort must implement CaptureProxyRegistrar")
	}
	reg.RegisterMentionHandler(recordingwire.CaptureKindLark, func(_ context.Context, mn recordingwire.LiveMention) {
		handledCh <- mn
	})
	reg.RegisterRelayHandler(recordingwire.CaptureKindLark, func(_ context.Context, req recordingwire.CaptureRelayRequest) (recordingwire.CaptureRelayResult, bool, error) {
		handlerMu.Lock()
		relayReqs = append(relayReqs, req)
		handlerMu.Unlock()
		return recordingwire.CaptureRelayResult{
			RelayID:    req.RelayID,
			Delivery:   recordingwire.RelayDeliverySpoken,
			FramedText: "Alice asked me to share: " + req.Text,
			WaitedMS:   320,
		}, true, nil
	})

	// Create an active caption-fallback meeting (no audio stream, only captions via AppendLive).
	recID := meetingRec
	started := time.Now().Add(-5 * time.Minute).UTC()
	_, err := capPort.Put(context.Background(), recID, recordingwire.RecordingUpload{
		Kind:          recordingwire.RecordingMeeting,
		Title:         "Weekly Stability Review",
		Device:        recordingwire.DeviceLark,
		Revision:      1,
		StartedAt:     started,
		Duration:      120,
		Attendance:    recordingwire.AttendanceListener,
		Transcription: recordingwire.TranscriptionDevice,
		Capture: &recordingwire.MeetingCapture{
			Kind:      recordingwire.CaptureKindLark,
			MeetingID: "mtg-100",
		},
		Segments: []kbwire.RecordingSegment{{Start: 0, End: 10, Text: "Bob: Welcome everyone."}},
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Append before-context (~20s before) + trigger line mentioning watch term IndexService.
	next, err := capPort.AppendLive(context.Background(), recID, 0, []recordingwire.LiveSegment{
		{Start: 5, End: 12, Text: "Bob: Earlier unrelated warmup."},
		{Start: 75, End: 82, Text: "Bob: Memory usage started rising at 10am."},
		{Start: 95, End: 100, Text: "Carol: Should we roll back IndexService before peak traffic?"},
	})
	if err != nil {
		t.Fatalf("AppendLive trigger: %v", err)
	}

	// Append after-context (~15s after) while the after-window timer is collecting.
	_, err = capPort.AppendLive(context.Background(), recID, next, []recordingwire.LiveSegment{
		{Start: 105, End: 112, Text: "Bob: Yes, let's confirm with the owner first."},
		{Start: 150, End: 155, Text: "Bob: Way past the 30s after window."},
	})
	if err != nil {
		t.Fatalf("AppendLive after: %v", err)
	}

	// Fire the scheduled 30 s after-window callback deterministically and await the handler on a channel.
	timerMu.Lock()
	gotDur := mentionAfterDur
	fireAfter := mentionAfterFn
	timerMu.Unlock()
	if gotDur != defaultMentionAfterWindow || fireAfter == nil {
		t.Fatalf("expected %v after-window timer to be scheduled, got dur=%v fn=%v", defaultMentionAfterWindow, gotDur, fireAfter != nil)
	}
	fireAfter()

	waitCtx, cancelWait := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelWait()
	var got recordingwire.LiveMention
	select {
	case got = <-handledCh:
	case <-waitCtx.Done():
		t.Fatal("timed out waiting for mention alert handler")
	}

	if got.Kind != recordingwire.MentionWatchTerm || got.Matched != "IndexService" {
		t.Fatalf("unexpected mention match: %+v", got)
	}
	if !got.AfterReady {
		t.Fatalf("expected AfterReady=true")
	}
	if len(got.Before) != 1 || !strings.Contains(got.Before[0].Text, "Memory usage") {
		t.Fatalf("unexpected before window: %+v", got.Before)
	}
	if len(got.After) != 1 || !strings.Contains(got.After[0].Text, "confirm with the owner") {
		t.Fatalf("unexpected after window: %+v", got.After)
	}

	// Verify push notification carried the MEETING_MENTION related key.
	m.f.mu.Lock()
	var foundPush *assistantwire.Notification
	wantKey := assistantwire.MeetingMentionKeyPrefix + recID + ":" + string(got.ID)
	for i := range m.f.pushes {
		if m.f.pushes[i].RelatedKey == wantKey {
			p := m.f.pushes[i]
			foundPush = &p
			break
		}
	}
	m.f.mu.Unlock()
	if foundPush == nil || foundPush.RecordingID != recID {
		t.Fatalf("expected mention push with related key %q", wantKey)
	}

	// Exercise owner actions via REST: keep_listening -> relay -> joining (mutes future alerts).
	keepOut := m.do(http.MethodPost, "/api/v1/recordings/"+recID+"/mentions/"+string(got.ID)+"/action", "", map[string]any{
		"action": "keep_listening",
	}, http.StatusOK)
	keepM, _ := keepOut["mention"].(map[string]any)
	if keepM["status"] != "keep_listening" {
		t.Fatalf("keep_listening response: %+v", keepOut)
	}

	relayOut := m.do(http.MethodPost, "/api/v1/recordings/"+recID+"/mentions/"+string(got.ID)+"/action", "", map[string]any{
		"action": "relay",
		"text":   "Hold off on rollback, I am checking now.",
	}, http.StatusOK)
	relayObj, _ := relayOut["relay"].(map[string]any)
	if relayObj["delivery"] != "spoken" {
		t.Fatalf("relay action response: %+v", relayOut)
	}

	joinOut := m.do(http.MethodPost, "/api/v1/recordings/"+recID+"/mentions/"+string(got.ID)+"/action", "", map[string]any{
		"action": "joining",
	}, http.StatusOK)
	joinM, _ := joinOut["mention"].(map[string]any)
	if joinM["status"] != "joining" {
		t.Fatalf("joining response: %+v", joinOut)
	}

	// Verify live-state and relay MCP tools work and are NEVER exposed in RoomTools().
	for _, rt := range m.s.RoomTools() {
		if rt.Name == toolMeetingRelay || rt.Name == toolMeetingLiveState {
			t.Fatalf("owner tool %s must never appear in RoomTools()", rt.Name)
		}
	}
	liveRes, ok := m.s.AssistantToolCall(context.Background(), toolMeetingLiveState, json.RawMessage(`{}`))
	if !ok || liveRes.IsError {
		t.Fatalf("meeting_live_state failed: ok=%v res=%+v", ok, liveRes)
	}
	if len(liveRes.Content) == 0 || !strings.Contains(liveRes.Content[0].Text, "IndexService") {
		t.Fatalf("meeting_live_state missing mention data: %+v", liveRes)
	}
	relayToolRes, ok := m.s.AssistantToolCall(context.Background(), toolMeetingRelay, json.RawMessage(`{"text":"Agree with plan B."}`))
	if !ok || relayToolRes.IsError || len(relayToolRes.Content) == 0 || !strings.Contains(relayToolRes.Content[0].Text, `"spoken"`) {
		t.Fatalf("meeting_relay tool failed: ok=%v res=%+v", ok, relayToolRes)
	}

	// Verify HTTP watch-list PUT/GET routes.
	putOut := m.do(http.MethodPut, "/api/v1/recordings/watch-list", "", map[string]any{
		"terms": []string{"IndexService", "SearchProxy"},
	}, http.StatusOK)
	terms, _ := putOut["terms"].([]any)
	if len(terms) != 2 || terms[1] != "SearchProxy" {
		t.Fatalf("PUT watch-list: %+v", putOut)
	}
	getOut := m.do(http.MethodGet, "/api/v1/recordings/watch-list", "", nil, http.StatusOK)
	if getOut["owner_name"] != "Alice" {
		t.Fatalf("GET watch-list: %+v", getOut)
	}

	// Verify GET .../live?parts=mentions includes the live mention list.
	liveViewOut := m.do(http.MethodGet, "/api/v1/recordings/"+recID+"/live?parts=mentions", "", nil, http.StatusOK)
	mentionsRaw, _ := liveViewOut["mentions"].([]any)
	if len(mentionsRaw) != 1 {
		t.Fatalf("GET live?parts=mentions: %+v", liveViewOut)
	}
}
