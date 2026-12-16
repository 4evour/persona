package voice

// Regression tests from independent review of #33462 (#33376).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/larkmeetingwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// RV1: a cross-computer ask_user question the manager classified as owner-only (irreversible / money / outward, or one
// its asker said cannot be undone) must stay on the phone.
func TestRV33462RemoteOwnerOnlyQuestionIsNotAskedByVoice(t *testing.T) {
	notUndoable := false
	for _, tc := range []struct {
		name string
		mod  func(*proto.Interaction)
	}{
		{"irreversible", func(ix *proto.Interaction) { ix.DecisionClass = proto.DecisionIrreversible }},
		{"outward", func(ix *proto.Interaction) { ix.DecisionClass = proto.DecisionOutward }},
		{"money", func(ix *proto.Interaction) { ix.DecisionClass = proto.DecisionMoney }},
		{"reversible_false", func(ix *proto.Interaction) { ix.Reversible = &notUndoable }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			hub := newFakeHub(t)
			hub.extraMachines = []proto.Machine{{ID: "m2", Name: "Linux Dev", Online: true}}
			hub.sessions["remote1"] = &fakeSession{id: "remote1", machine: "m2", status: "needs_you",
				look: func(s *proto.Session) { s.Title = "Release cleanup"; s.Agent = "claude" }}
			hub.sessions["remote2"] = &fakeSession{id: "remote2", machine: "m2", status: "needs_you",
				look: func(s *proto.Session) { s.Title = "Cache refactor"; s.Agent = "claude" }}
			risky := proto.Interaction{ID: "q_risky", MachineID: "m2", SessionID: "remote1", Kind: proto.IxQuestion, ToolName: "ask_user",
				CreatedAt: now.Add(-2 * time.Minute), ExpiresAt: now.Add(time.Hour),
				Questions: []proto.Question{{Question: "Delete the three old release branches?",
					Options: []proto.QuestionOption{{Label: "Yes"}, {Label: "No"}}}}}
			tc.mod(&risky)
			safe := proto.Interaction{ID: "q_safe", MachineID: "m2", SessionID: "remote2", Kind: proto.IxQuestion,
				CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
				Questions: []proto.Question{{Question: "Use Redis or in-memory?",
					Options: []proto.QuestionOption{{Label: "Redis"}, {Label: "In-memory"}}}}}
			hub.cards = []proto.Interaction{risky, safe}
			up := boundUpstream(t, false)
			pl := testPlugin(t, liveProvider(up), hub.server(t))
			a := dialApp(t, pl, boundStart("main1", nil))
			a.until(ofType("ready"))
			// Remote cards are asked oldest first: the owner-only card (older) would come first if it is asked at all.
			first := content(up.nextMatch("a remote question asked by voice", func(f map[string]any) bool {
				return said(f) && (strings.Contains(content(f), "Delete the three") || strings.Contains(content(f), "Use Redis"))
			}))
			if strings.Contains(first, "Delete the three") {
				a.send(map[string]any{"type": "text", "text": "Yes"})
				_ = up.nextMatch(on("dlg1"))
				t.Errorf("owner-only (%s) ask_user card from another computer was asked by voice; resolutions after saying Yes: %+v",
					tc.name, hub.resolutions())
			}
		})
	}
}

// rvHub is a minimal hub for the read tools: one Private ("Just me") question card on another computer.
func rvHub(t *testing.T, cards []proto.Interaction) *hubClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/todos":
			_ = json.NewEncoder(w).Encode(map[string]any{"todos": []map[string]any{}})
		case "/api/v1/interactions":
			_ = json.NewEncoder(w).Encode(map[string]any{"interactions": cards})
		case "/api/v1/machines":
			_ = json.NewEncoder(w).Encode(map[string]any{"machines": []proto.Machine{{ID: "m2", Name: "Linux Dev", Online: true}}})
		case "/api/v1/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []proto.Session{{MachineID: "m2", SessionID: "s1",
				Title: "Health check-in", State: proto.StateNeedsYou, UpdatedAt: time.Now()}}})
		case "/api/v1/assistant":
			_ = json.NewEncoder(w).Encode(map[string]any{"machine_id": "m", "main": "main1"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return newHubClient(srv.URL, "rv-token")
}

// RV2: a Private card (raised in a "Just me" turn) says nothing of what it asks outside the app: the main conversation's
// briefing shows it only as "a private card" (assistant/briefing_waits.go). The new voice read tools and the post-call
// briefing must not speak its question text.
func TestRV33462PrivateCardTextNotSpokenByReadToolsOrBriefing(t *testing.T) {
	const secret = "SECRET-PRIVATE-QUESTION blood test results"
	card := proto.Interaction{ID: "ix_private", MachineID: "m2", SessionID: "s1", Kind: proto.IxQuestion, Private: true,
		CreatedAt: time.Now().UTC(), Questions: []proto.Question{{Question: secret, Options: []proto.QuestionOption{{Label: "Yes"}, {Label: "No"}}}}}
	hub := rvHub(t, []proto.Interaction{card})
	for _, tool := range []string{"todo_list", "list_agents"} {
		if out := runTool(t.Context(), hub, i18n.En, tool, `{}`); strings.Contains(out, "SECRET-PRIVATE-QUESTION") {
			t.Errorf("%s speaks a Private card's question:\n%s", tool, out)
		}
	}
	mem := newBriefingMemory(t.TempDir(), nil)
	mem.recordHangup("Owner", time.Now().Add(-time.Hour), nil, nil)
	b := mem.computeBriefing("Owner", []proto.Session{{MachineID: "m2", SessionID: "s1", Title: "Health check-in",
		State: proto.StateNeedsYou, UpdatedAt: time.Now()}}, map[string]string{"m2": "Linux Dev"}, []proto.Interaction{card}, nil)
	if b != nil {
		for _, it := range b.Stuck {
			if strings.Contains(it.Detail, "SECRET-PRIVATE-QUESTION") {
				t.Errorf("post-call briefing speaks a Private card's question: %+v", it)
			}
		}
	}
}

// RV3: a meeting-room call keeps exactly delegate_task (+ remain_silent in duplex). Even when the model emits a call to
// one of the new tools, it is ignored and the hub is never asked (no inbox read, no draft card).
func TestRV33462MeetingCallNeverRunsNewTools(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	pl := testPlugin(t, liveProvider(newFakeUpstream(t, func(*fakeUpstream, *websocket.Conn, map[string]any) {})), srv)
	for _, continuous := range []bool{false, true} {
		c := &conversation{pl: pl, ctx: t.Context(), out: make(chan outFrame, 16), delegations: map[string]int{},
			unacked: map[string]*sentWords{}, p: &Provider{Dialect: DialectLive}, w: liveWire{}, version: 2,
			meeting: &meetingCall{recording: "rec1", continuous: continuous}}
		for _, name := range []string{"inbox_list", "calendar_upcoming", "draft_reply", "list_agents", "todo_list", "search_knowledge", "send_to_agent"} {
			c.runTool(0, event{id: "d-" + name, callID: "c-" + name, name: name, args: `{"inbox_id":"in_1","instruction":"say yes","query":"x"}`})
		}
		select {
		case f := <-c.out:
			t.Fatalf("meeting call (continuous=%v) answered an undeclared tool: %s", continuous, f.text)
		default:
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 0 {
		t.Fatalf("a meeting call reached the hub through an undeclared tool: %v", seen)
	}
}

// RV4: calendar_upcoming attaches "what was said last time" only when the recording can be confirmed to be that meeting.
// An unrelated recording that merely mentions the title must not be attributed to the meeting.
func TestRV33462CalendarLastSummaryOnlyFromTheSameMeeting(t *testing.T) {
	start := time.Now().Add(time.Hour).UTC().Truncate(time.Minute)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/meetings/lark/upcoming":
			_ = json.NewEncoder(w).Encode(larkmeetingwire.CalendarUpcomingEvents{Calendar: larkmeetingwire.LarkCalendarAccessReady,
				Events: []larkmeetingwire.CalendarUpcomingEvent{{EventID: "ev1", Title: "Weekly Sync", Start: start, End: start.Add(30 * time.Minute)}}})
		case "/api/v1/kb-search":
			// The only recording the search finds is a different team's budget review that mentions a weekly sync.
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{
				"entry": map[string]any{"kind": "recordings", "id": "rec_budget", "name": "Finance Budget Review",
					"one_line": "Alex Example cut the travel budget by 20% at 09:15; moved to the weekly sync."},
			}}})
		case "/api/v1/assistant":
			_ = json.NewEncoder(w).Encode(map[string]any{"machine_id": "m", "main": "main1"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	out := runTool(t.Context(), newHubClient(srv.URL, "rv-token"), i18n.En, "calendar_upcoming", `{}`)
	if strings.Contains(out, "Alex Example") || strings.Contains(out, "09:15") {
		t.Errorf("calendar_upcoming attributes another meeting's recording to Weekly Sync:\n%s", out)
	}
}

// RV7: when the hub cannot read the calendar (meeting joins off: 409; an older hub: 404), the tool must say it could
// not read the calendar, never that there are no meetings.
func TestRV33462CalendarUnavailableIsNotNoMeetings(t *testing.T) {
	for _, status := range []int{http.StatusConflict, http.StatusNotFound} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/meetings/lark/upcoming" {
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "off", "code": "lark_meeting_join_off"})
				return
			}
			http.NotFound(w, r)
		}))
		out := runTool(t.Context(), newHubClient(srv.URL, "rv-token"), i18n.En, "calendar_upcoming", `{}`)
		srv.Close()
		if strings.Contains(out, "No upcoming meetings") {
			t.Errorf("HTTP %d: an unreadable calendar is told as no meetings:\n%s", status, out)
		}
	}
}

// RV8: a hub that does not publish the card (an older hub ignores publish_suggestion and answers only {"text"}) must
// not be told to the user as "saved as a confirmation card on your phone".
func TestRV33462DraftWithoutPublishedCardIsNotClaimed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/inbox":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{"id": "in_1", "source": "lark",
				"sender": "Sam Example", "title": "Status", "summary": "Can you check the deploy?", "tier": "action"}}})
		case "/api/v1/inbox/in_1/draft":
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "Sure, I will check after lunch."}) // no suggestion_version
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	out := runTool(t.Context(), newHubClient(srv.URL, "rv-token"), i18n.En, "draft_reply", `{"inbox_id":"in_1","instruction":"say after lunch"}`)
	if strings.Contains(out, "confirmation card on the user's phone") {
		t.Errorf("no card was published (no suggestion_version), yet the model is told one is on the phone:\n%s", out)
	}
}

// RV9: what the briefing file holds on disk. Must contain no secrets, names, links, or unsalted owner-name hashes.
func TestRV33462BriefingFileOnDisk(t *testing.T) {
	dir := t.TempDir()
	mem := newBriefingMemory(dir, nil)
	mem.recordHangup("Alex Example", time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC),
		[]proto.Session{{MachineID: "laptop", SessionID: "s-1", Title: "SECRET-TITLE", State: proto.StateWorking, LastText: "SECRET-TEXT https://example.com/x"}},
		[]proto.Interaction{{ID: "ix_1", MachineID: "laptop", SessionID: "s-1", Kind: proto.IxQuestion,
			Questions: []proto.Question{{Question: "SECRET-QUESTION"}}}})
	raw, err := os.ReadFile(filepath.Join(dir, briefingFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("call_briefing.json: %s", raw)
	for _, bad := range []string{"SECRET", "example.com", "Alex", "alex"} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("briefing file holds %q", bad)
		}
	}
	sum := sha256.Sum256([]byte("alex example"))
	if guess := "o_" + hex.EncodeToString(sum[:8]); strings.Contains(string(raw), guess) {
		t.Errorf("owner key %s is unsalted sha256(lower(name))[:8]: a dictionary of names recovers it", guess)
	}
}
