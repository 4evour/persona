package voice

// Second-round independent review regression tests for #33462 (#33376), plus real-shape recording metadata,
// protocol-1 schedule_list, and agent-call hangup watermark coverage.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/larkmeetingwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

// RR2-1: a remote red-line question card (push, deploy, release, delete, send, production) from another computer
// must never be asked or answered by voice, whether or not the assistant stamped ix.Delegate (or an older manager
// omitted OwnerOnly). Call logs must never carry the remote card's question, computer name, or task title.
func TestRR2RemoteRedLineIsNotAnsweredByVoice(t *testing.T) {
	for _, tc := range []struct {
		name     string
		delegate *proto.Delegate
	}{
		{"left_to_owner_by_delegate", &proto.Delegate{What: "Production release", Recommend: "No",
			Reason: "A red line: it cannot be undone and customers see it, so the owner decides."}},
		{"plain_agent_question", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			hub := newFakeHub(t)
			hub.extraMachines = []proto.Machine{{ID: "m2", Name: "SECRETMACHINE Linux", Online: true}}
			hub.sessions["remote1"] = &fakeSession{id: "remote1", machine: "m2", status: "needs_you",
				look: func(s *proto.Session) { s.Title = "SECRETTITLE release train"; s.Agent = "claude" }}
			hub.sessions["remote2"] = &fakeSession{id: "remote2", machine: "m2", status: "needs_you",
				look: func(s *proto.Session) { s.Title = "Cache refactor"; s.Agent = "claude" }}
			redLine := proto.Interaction{ID: "q_redline", MachineID: "m2", SessionID: "remote1", Kind: proto.IxQuestion, ToolName: "AskUserQuestion",
				CreatedAt: now.Add(-2 * time.Minute), ExpiresAt: now.Add(time.Hour),
				Questions: []proto.Question{{Question: "Push the SECRETQ release tag to production now?",
					Options: []proto.QuestionOption{{Label: "Yes"}, {Label: "No"}}}},
				Delegate: tc.delegate}
			safe := proto.Interaction{ID: "q_safe", MachineID: "m2", SessionID: "remote2", Kind: proto.IxQuestion,
				CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
				Questions: []proto.Question{{Question: "Use Redis or in-memory?",
					Options: []proto.QuestionOption{{Label: "Redis"}, {Label: "In-memory"}}}}}
			hub.cards = []proto.Interaction{redLine, safe}
			up := boundUpstream(t, false)
			pl := testPlugin(t, liveProvider(up), hub.server(t))
			var logBuf strings.Builder
			var mu sync.Mutex
			pl.logger.SetOutput(&workContextLogWriter{mu: &mu, b: &logBuf})
			a := dialApp(t, pl, boundStart("main1", nil))
			a.until(ofType("ready"))
			// Remote cards are asked oldest first: the red-line card (older) comes first if it is asked at all.
			first := content(up.nextMatch("a remote question asked by voice", func(f map[string]any) bool {
				return said(f) && (strings.Contains(content(f), "SECRETQ") || strings.Contains(content(f), "Use Redis"))
			}))
			if strings.Contains(first, "SECRETQ") {
				a.send(map[string]any{"type": "text", "text": "Yes"})
				_ = up.nextMatch(on("dlg1"))
				var got []string
				for _, r := range hub.resolutions() {
					raw, _ := json.Marshal(r.Res.Answers)
					got = append(got, r.ID+" "+string(raw))
				}
				t.Errorf("a red-line card from another computer (%s) was asked by voice; resolved after a spoken Yes: %v", tc.name, got)
			}
			mu.Lock()
			logged := logBuf.String()
			mu.Unlock()
			for _, secret := range []string{"SECRETQ", "SECRETMACHINE", "SECRETTITLE", "Use Redis"} {
				if strings.Contains(logged, secret) {
					t.Errorf("call log carries %q:\n%s", secret, logged)
				}
			}
		})
	}
}

// rr2CalendarHub serves one upcoming event and a recordings search whose only hit has the given name/one_line and meta.
func rr2CalendarHub(t *testing.T, ev larkmeetingwire.CalendarUpcomingEvent, hitName, hitLine string, meta map[string]any) *hubClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/meetings/lark/upcoming":
			_ = json.NewEncoder(w).Encode(larkmeetingwire.CalendarUpcomingEvents{Calendar: larkmeetingwire.LarkCalendarAccessReady,
				Events: []larkmeetingwire.CalendarUpcomingEvent{ev}})
		case "/api/v1/kb-search":
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{
				"entry": map[string]any{"kind": "recordings", "id": "rec_other", "name": hitName, "one_line": hitLine},
			}}})
		case "/api/v1/kb/recordings/rec_other":
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "recordings", "id": "rec_other", "meta": meta, "summary": hitLine})
		case "/api/v1/assistant":
			_ = json.NewEncoder(w).Encode(map[string]any{"machine_id": "m", "main": "main1"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return newHubClient(srv.URL, "rr2-token")
}

// RR2-2: calendar_upcoming must inspect metadata before any title match and reject a recording whose metadata names
// a different calendar event, as well as generic short titles like "1:1".
func TestRR2CalendarNoteNotFromAnotherEventWithTheSameTitle(t *testing.T) {
	start := time.Now().Add(time.Hour).UTC().Truncate(time.Minute)
	ev := larkmeetingwire.CalendarUpcomingEvent{EventID: "ev_mine", Title: "1:1", Start: start, End: start.Add(30 * time.Minute)}
	hub := rr2CalendarHub(t, ev, "1:1", "Sam Example: the offer is 20% below band; decide by Friday 17:00.",
		map[string]any{"event_id": "ev_someone_else", "name": "1:1"})
	out := runTool(t.Context(), hub, i18n.En, "calendar_upcoming", `{}`)
	if !strings.Contains(out, "1:1") {
		t.Fatalf("control: the event itself is missing:\n%s", out)
	}
	if strings.Contains(out, "Sam Example") || strings.Contains(out, "20%") {
		t.Errorf("calendar_upcoming attaches a recording whose metadata names another event (event_id ev_someone_else) to ev_mine:\n%s", out)
	}
}

// F3: verify real recordingwire.Recording + meeting.json capture metadata shapes: capture.meeting_no, meeting/items
// events/<id> links, conflicting event links rejecting identical non-generic titles, calendar.title + started_at, and
// rejection of generic short titles ("1:1", "周会", "Standup") when metadata has no link.
func TestCalendarRecordingRealMetaShapeAndGenericTitle(t *testing.T) {
	evStart := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	prevWeek := evStart.AddDate(0, 0, -7)

	runCase := func(t *testing.T, ev larkmeetingwire.CalendarUpcomingEvent, hitName, note string, meta map[string]any, meetingNoMatched, meetingNoConflict bool) string {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/meetings/lark/upcoming":
				_ = json.NewEncoder(w).Encode(larkmeetingwire.CalendarUpcomingEvents{
					Calendar: larkmeetingwire.LarkCalendarAccessReady,
					Events:   []larkmeetingwire.CalendarUpcomingEvent{ev},
				})
			case "/api/v1/kb-search":
				if meetingNoConflict && r.URL.Query().Get("meeting_no") != "" {
					_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
					return
				}
				body := map[string]any{"results": []map[string]any{{
					"entry": map[string]any{"kind": "recordings", "id": "rec_real", "name": hitName, "one_line": note},
				}}}
				if meetingNoMatched && r.URL.Query().Get("meeting_no") == normalizeMeetingNo(ev.MeetingNo) {
					body["meeting_no_matched"] = true
				}
				_ = json.NewEncoder(w).Encode(body)
			case "/api/v1/kb/recordings/rec_real":
				_ = json.NewEncoder(w).Encode(map[string]any{"detail": map[string]any{
					"kind": "recordings", "id": "rec_real", "meta": meta, "summary": note,
				}})
			case "/api/v1/assistant":
				_ = json.NewEncoder(w).Encode(map[string]any{"timezone": "UTC"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		return runTool(t.Context(), newHubClient(srv.URL, "t"), i18n.En, "calendar_upcoming", `{}`)
	}

	t.Run("server_meeting_no_matches_even_for_generic_title_without_exposing_number", func(t *testing.T) {
		ev := larkmeetingwire.CalendarUpcomingEvent{EventID: "ev_1", Title: "Standup", MeetingNo: "123 456 789", Start: evStart, End: evStart.Add(30 * time.Minute), HasVideo: true}
		out := runCase(t, ev, "Standup", "NOTE-CAPTURE-MATCH", map[string]any{
			"name": "Standup", "started_at": prevWeek,
		}, true, false)
		if !strings.Contains(out, "NOTE-CAPTURE-MATCH") {
			t.Fatalf("server meeting_no_matched should match:\n%s", out)
		}
	})

	t.Run("server_meeting_no_conflict_rejects", func(t *testing.T) {
		ev := larkmeetingwire.CalendarUpcomingEvent{EventID: "ev_1", Title: "Q3 Budget Architecture Review", MeetingNo: "123456789", Start: evStart, End: evStart.Add(30 * time.Minute), HasVideo: true}
		out := runCase(t, ev, "Q3 Budget Architecture Review", "NOTE-WRONG-ROOM", map[string]any{
			"name": "Q3 Budget Architecture Review", "started_at": prevWeek,
		}, false, true)
		if strings.Contains(out, "NOTE-WRONG-ROOM") {
			t.Fatalf("conflicting server meeting_no filter must reject:\n%s", out)
		}
	})

	t.Run("meeting_ref_events_series_matches", func(t *testing.T) {
		ev := larkmeetingwire.CalendarUpcomingEvent{EventID: "ev_series_1700604800", Title: "Q3 Budget Review", Start: evStart, End: evStart.Add(time.Hour)}
		out := runCase(t, ev, "Q3 Budget Review", "NOTE-SERIES-MATCH", map[string]any{
			"name": "Q3 Budget Review", "started_at": prevWeek,
			"meeting": recordingwire.MeetingRef{Kind: recordingwire.MeetingRefEvents, ID: "ev_series_1700000000", Name: "Q3 Budget Review"},
			"items":   []string{"events/ev_series_1700000000"},
		}, false, false)
		if !strings.Contains(out, "NOTE-SERIES-MATCH") {
			t.Fatalf("recurring events/<id> series should match:\n%s", out)
		}
	})

	t.Run("meeting_ref_events_conflict_rejects_same_specific_title", func(t *testing.T) {
		ev := larkmeetingwire.CalendarUpcomingEvent{EventID: "ev_mine", Title: "Q3 Budget Architecture Review", Start: evStart, End: evStart.Add(time.Hour)}
		out := runCase(t, ev, "Q3 Budget Architecture Review", "NOTE-OTHER-EVENT", map[string]any{
			"name": "Q3 Budget Architecture Review", "started_at": prevWeek,
			"meeting": recordingwire.MeetingRef{Kind: recordingwire.MeetingRefEvents, ID: "ev_someone_else", Name: "Q3 Budget Architecture Review"},
			"items":   []string{"events/ev_someone_else"},
		}, false, false)
		if strings.Contains(out, "NOTE-OTHER-EVENT") {
			t.Fatalf("conflicting meeting events/<id> must reject even on identical non-generic title:\n%s", out)
		}
	})

	t.Run("calendar_title_and_time_matches_recurring_slot", func(t *testing.T) {
		ev := larkmeetingwire.CalendarUpcomingEvent{EventID: "ev_cal", Title: "Q3 Architecture Review", Start: evStart, End: evStart.Add(time.Hour)}
		out := runCase(t, ev, "Q3 Architecture Review", "NOTE-CAL-MATCH", map[string]any{
			"name": "Q3 Architecture Review", "started_at": prevWeek,
			"calendar": recordingwire.RecordingCalendar{Title: "Q3 Architecture Review"},
		}, false, false)
		if !strings.Contains(out, "NOTE-CAL-MATCH") {
			t.Fatalf("real calendar.title + started_at should match:\n%s", out)
		}
	})

	for _, generic := range []string{"1:1", "周会", "Standup"} {
		t.Run("generic_unlinked_title_rejected_"+generic, func(t *testing.T) {
			ev := larkmeetingwire.CalendarUpcomingEvent{EventID: "ev_gen", Title: generic, Start: evStart, End: evStart.Add(30 * time.Minute)}
			out := runCase(t, ev, generic, "NOTE-GENERIC-LEAK", map[string]any{"name": generic, "started_at": prevWeek}, false, false)
			if strings.Contains(out, "NOTE-GENERIC-LEAK") {
				t.Fatalf("unlinked generic title %q must not attach a recording:\n%s", generic, out)
			}
		})
	}
}

// RR2-3 (control): a private calendar event says nothing but its time, even when a keyword names its title, attendee
// or room, and no recording is looked up for it.
func TestRR2PrivateCalendarEventSaysOnlyItsTime(t *testing.T) {
	start := time.Now().Add(time.Hour).UTC().Truncate(time.Minute)
	var mu sync.Mutex
	var searched []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/meetings/lark/upcoming":
			_ = json.NewEncoder(w).Encode(larkmeetingwire.CalendarUpcomingEvents{Calendar: larkmeetingwire.LarkCalendarAccessReady,
				Events: []larkmeetingwire.CalendarUpcomingEvent{{EventID: "ev_p", Title: "SECRETEVENT therapy", Start: start,
					End: start.Add(time.Hour), Location: "SECRETROOM clinic", OrganizerName: "SECRETORG Example",
					Attendees: []string{"SECRETPERSON Example"}, Private: true}}})
		case "/api/v1/kb-search":
			mu.Lock()
			searched = append(searched, r.URL.Query().Get("q"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	hub := newHubClient(srv.URL, "rr2-token")
	for _, args := range []string{`{}`, `{"query":"therapy"}`, `{"query":"SECRETPERSON"}`, `{"query":"clinic"}`} {
		out := runTool(t.Context(), hub, i18n.En, "calendar_upcoming", args)
		for _, secret := range []string{"SECRETEVENT", "SECRETROOM", "SECRETORG", "SECRETPERSON", "therapy", "clinic"} {
			if strings.Contains(out, secret) {
				t.Errorf("args %s: a private event leaks %q:\n%s", args, secret, out)
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(searched) != 0 {
		t.Errorf("recordings were searched for a private event: %q", searched)
	}
}

// RR2-4 (control): an @all-only notice is not an @-mention (filter mentions), an @all that also @-mentions the owner is,
// and the opening pulse (needs_you) does not mark an @all-only notice as a mention.
func TestRR2AtAllOnlyIsNotAMention(t *testing.T) {
	now := time.Now()
	type lark = struct {
		AtMe            bool   `json:"at_me"`
		AtAll           bool   `json:"at_all"`
		MentionPosition string `json:"mention_position"`
	}
	rows := []voiceInboxRow{
		{ID: "in_all_fyi", Source: "lark", Title: "ALLFYI holiday notice", Tier: "fyi", UpdatedAt: now, Lark: &lark{AtAll: true, MentionPosition: "12"}},
		{ID: "in_all_action", Source: "lark", Title: "ALLACTION fill the survey", Tier: "action", UpdatedAt: now, Lark: &lark{AtAll: true, MentionPosition: "13"}},
		{ID: "in_all_and_me", Source: "lark", Title: "ALLANDME review please", Tier: "fyi", UpdatedAt: now, Lark: &lark{AtAll: true, AtMe: true, MentionPosition: "14"}},
	}
	got := formatVoiceInbox(rows, "mentions", "", "", 10, nil)
	if len(got) != 1 || got[0].Ref != "in_all_and_me" || !got[0].Mentioned {
		t.Errorf("filter mentions = %+v, want only the @all that also @-mentions the owner", got)
	}
	for _, it := range formatVoiceInbox(rows, "needs_you", "", "", 10, nil) {
		if it.Ref != "in_all_and_me" && it.Mentioned {
			t.Errorf("needs_you marks an @all-only notice as a mention: %+v", it)
		}
	}
}

// RR2-7: a hub from before this change ignores ai_visible=1 and answers GET /api/v1/inbox with the owner's whole list
// (no "ai_visible": true). inbox_list must not speak any of it, and draft_reply must not even ask that hub for a draft.
func TestRR2OldHubInboxFailsClosed(t *testing.T) {
	var mu sync.Mutex
	var drafts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/inbox":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{"id": "in_hidden", "source": "lark",
				"sender": "SECRETSENDER Example", "title": "SECRETTITLE salary review", "summary": "SECRETBODY", "tier": "action", "urgent": true}},
				"triage": map[string]any{}})
		case strings.HasSuffix(r.URL.Path, "/draft"):
			mu.Lock()
			drafts++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"text": "SECRETDRAFT"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	hub := newHubClient(srv.URL, "rr2-token")
	for _, tc := range []struct{ tool, args string }{
		{"inbox_list", `{}`}, {"inbox_list", `{"filter":"all","query":"salary"}`},
		{"draft_reply", `{"inbox_id":"in_hidden","text":"Sure."}`},
	} {
		out := runTool(t.Context(), hub, i18n.En, tc.tool, tc.args)
		if strings.Contains(out, "SECRET") {
			t.Errorf("%s %s on an older hub speaks the unfiltered inbox:\n%s", tc.tool, tc.args, out)
		}
		if !strings.Contains(out, "needs an update") {
			t.Errorf("%s %s on an older hub does not say the server needs an update:\n%s", tc.tool, tc.args, out)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if drafts != 0 {
		t.Errorf("draft_reply asked an older hub for a draft %d time(s)", drafts)
	}
}

// F4: protocol-1 ordinary calls declare schedule_list without calendar_upcoming, so schedule_list's description must
// not point to calendar_upcoming there; protocol-2 bound calls declare calendar_upcoming and do point to it.
func TestProtocol1ScheduleListDoesNotMentionCalendarUpcoming(t *testing.T) {
	find := func(decls []toolDecl, name string) string {
		for _, d := range decls {
			if d.Name == name {
				return d.Description
			}
		}
		t.Fatalf("tool %q not declared", name)
		return ""
	}
	p1 := find(toolDecls(toolNames, false, "en"), "schedule_list")
	if strings.Contains(p1, "calendar_upcoming") {
		t.Errorf("protocol-1 schedule_list points to nonexistent calendar_upcoming: %q", p1)
	}
	p2 := find(toolDecls(boundTools, false, "en"), "schedule_list")
	if !strings.Contains(p2, "calendar_upcoming") {
		t.Errorf("protocol-2 schedule_list should mention calendar_upcoming: %q", p2)
	}
}

// F8: hanging up an agent-bound call must not overwrite the owner's main-call hangup watermark.
func TestRecordHangupSkipsAgentBoundCalls(t *testing.T) {
	dir := t.TempDir()
	mem := newBriefingMemory(dir, nil)
	prev := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	mem.recordHangup("Owner", prev, []proto.Session{{MachineID: "m1", SessionID: "s1", State: proto.StateWorking}}, []proto.Interaction{})

	pl := &Plugin{cfg: Config{Owner: "Owner"}, briefing: mem}
	agentCall := &conversation{
		pl:      pl,
		started: true,
		role:    roleFull,
		target:  &boundTarget{Kind: "agent", MachineID: "m1", SessionID: "s1"},
	}
	agentCall.recordHangup()
	if got, ok := mem.lastHangup("Owner"); !ok || !got.HangupAt.Equal(prev) {
		t.Fatalf("agent-bound hangup moved watermark from %v to %v (ok=%v)", prev, got.HangupAt, ok)
	}

	mainCall := &conversation{
		pl:      pl,
		started: true,
		role:    roleFull,
		target:  &boundTarget{Kind: "main", MachineID: "m1", SessionID: "main1"},
	}
	mainCall.recordHangup()
	if got, ok := mem.lastHangup("Owner"); !ok || !got.HangupAt.After(prev) {
		t.Fatalf("main-bound hangup did not advance watermark: %v <= %v (ok=%v)", got.HangupAt, prev, ok)
	}
}
