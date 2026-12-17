package extmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/extwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/recordinghost"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

// serveMeetingLiveExtensionForTest is the PERSONA_TEST_PLUGIN=meetinglive fixture.
// It logs every event.meeting.live notification as one JSON line to MEETING_LIVE_EVENTS_LOG,
// and implements the mcp_tools write tool "meetinglive_relay" whose do handler posts to
// MEETING_LIVE_RELAY_URL while mcp_tools.do is actively running.
func serveMeetingLiveExtensionForTest() {
	eventsLog := os.Getenv("MEETING_LIVE_EVENTS_LOG")
	relayURL := os.Getenv("MEETING_LIVE_RELAY_URL")
	relayRepeat := os.Getenv("MEETING_LIVE_RELAY_REPEAT") == "1"
	relayTextOverride := os.Getenv("MEETING_LIVE_RELAY_TEXT_OVERRIDE")
	reqIDFile := os.Getenv("MEETING_LIVE_REQID_FILE")

	var mu sync.Mutex
	appendLine := func(path string, v any) {
		if path == "" {
			return
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		defer f.Close()
		_, _ = f.Write(append(raw, '\n'))
	}

	// Tee raw stdin JSON-RPC frames in exact wire arrival order before ext.Serve dispatches handlers concurrently.
	inReader := io.Reader(os.Stdin)
	if eventsLog != "" {
		pr, pw := io.Pipe()
		inReader = pr
		go func() {
			defer pw.Close()
			buf := make([]byte, 32*1024)
			var pending []byte
			for {
				n, err := os.Stdin.Read(buf)
				if n > 0 {
					chunk := buf[:n]
					pending = append(pending, chunk...)
					for {
						idx := bytes.IndexByte(pending, '\n')
						if idx < 0 {
							break
						}
						line := bytes.TrimSpace(pending[:idx])
						pending = pending[idx+1:]
						var frame struct {
							Event  string          `json:"event"`
							Params json.RawMessage `json:"params"`
						}
						if json.Unmarshal(line, &frame) == nil {
							switch frame.Event {
							case "event.meeting.live":
								var ev map[string]any
								if json.Unmarshal(frame.Params, &ev) == nil {
									appendLine(eventsLog, ev)
								}
							case "event.agent.finished":
								appendLine(eventsLog, map[string]any{"sentinel": true})
							}
						}
					}
					if _, werr := pw.Write(chunk); werr != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
	}

	_ = ext.Serve(context.Background(), inReader, os.Stdout, ext.Program{
		ID:      "meetinglive",
		Version: "1.0.0",
		Namespaces: map[string]ext.Handler{
			"event": func(_ context.Context, _ string, _ json.RawMessage) (any, error) {
				return nil, nil
			},
			"mcp_tools": func(ctx context.Context, method string, raw json.RawMessage) (any, error) {
				switch method {
				case "describe":
					return wire.MCPToolDescribeResult{Summary: "Relay approved text into the live meeting"}, nil
				case "do":
					var p wire.MCPToolDoParams
					if err := json.Unmarshal(raw, &p); err != nil {
						return nil, err
					}
					if reqIDFile != "" {
						_ = os.WriteFile(reqIDFile, []byte(string(p.RequestID)), 0o600)
					}
					var args struct {
						RecordingID string `json:"recording_id"`
						Delivery    string `json:"delivery"`
						Text        string `json:"text"`
					}
					_ = json.Unmarshal(p.Args, &args)
					sendText := args.Text
					if relayTextOverride != "" {
						sendText = relayTextOverride
					}
					if relayURL == "" {
						return wire.MCPToolCallResult{Text: "no-relay-url"}, nil
					}
					doPost := func() (int, string, error) {
						body, _ := json.Marshal(map[string]any{
							"delivery":   args.Delivery,
							"text":       sendText,
							"request_id": string(p.RequestID),
						})
						req, err := http.NewRequestWithContext(ctx, http.MethodPost, relayURL+"/api/v1/meetings/live/"+args.RecordingID+"/relay", bytes.NewReader(body))
						if err != nil {
							return 0, "", err
						}
						req.Header.Set("Content-Type", "application/json")
						resp, err := http.DefaultClient.Do(req)
						if err != nil {
							return 0, "", err
						}
						defer resp.Body.Close()
						out, _ := io.ReadAll(resp.Body)
						return resp.StatusCode, strings.TrimSpace(string(out)), nil
					}
					code1, body1, err := doPost()
					if err != nil {
						return nil, err
					}
					if relayRepeat {
						code2, body2, err := doPost()
						if err != nil {
							return nil, err
						}
						return wire.MCPToolCallResult{Text: fmt.Sprintf("%d:%s|%d:%s", code1, body1, code2, body2)}, nil
					}
					return wire.MCPToolCallResult{Text: fmt.Sprintf("%d:%s", code1, body1)}, nil
				}
				return nil, nil
			},
		},
	})
}

type liveTestFeed struct {
	cb       recordinghost.CaptureCallbacks
	canSpeak bool
}

func (f *liveTestFeed) Start(*recordingwire.Timeline) error                { return nil }
func (f *liveTestFeed) Audio([]byte) error                                 { return nil }
func (f *liveTestFeed) Seek(float64) error                                 { return nil }
func (f *liveTestFeed) Role(float64, string) error                         { return nil }
func (f *liveTestFeed) Speaking(bool, float64, string) error               { return nil }
func (f *liveTestFeed) SetCanSpeak(v bool)                                 { f.canSpeak = v }
func (f *liveTestFeed) SetSpeakUnavailable(recordingwire.SpeakUnavailable) {}
func (f *liveTestFeed) End(float64) error                                  { return nil }
func (f *liveTestFeed) Close() error                                       { return nil }
func (f *liveTestFeed) Done() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

type liveTestCapture struct {
	mu        sync.Mutex
	actives   map[string]recordingwire.ActiveCapture
	snapshots map[string]recordingwire.CaptureLiveSnapshot
	live      map[string][]recordingwire.LiveSegment
	lastFeed  *liveTestFeed
}

func newLiveTestCapture() *liveTestCapture {
	return &liveTestCapture{
		actives:   map[string]recordingwire.ActiveCapture{},
		snapshots: map[string]recordingwire.CaptureLiveSnapshot{},
		live:      map[string][]recordingwire.LiveSegment{},
	}
}

func (c *liveTestCapture) Put(_ context.Context, id string, u recordingwire.RecordingUpload) (recordingwire.RecordingPut, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if u.Complete || u.EndedAt != nil {
		delete(c.actives, id)
		snap := c.snapshots[id]
		snap.Complete = true
		c.snapshots[id] = snap
		return recordingwire.RecordingPut{Status: recordingwire.RecordingStored}, nil
	}
	ac := c.actives[id]
	ac.ID = recordingwire.ID(id)
	ac.Title = u.Title
	ac.StartedAt = u.StartedAt
	ac.Device = u.Device
	ac.Attendance = u.Attendance
	if u.Capture != nil {
		ac.Capture = *u.Capture
	}
	c.actives[id] = ac
	snap := c.snapshots[id]
	snap.Title = u.Title
	snap.StartedAt = u.StartedAt
	c.snapshots[id] = snap
	return recordingwire.RecordingPut{Status: recordingwire.RecordingStored}, nil
}

func (c *liveTestCapture) OpenFeed(_ context.Context, _ string, cb recordinghost.CaptureCallbacks) (recordinghost.CaptureFeed, error) {
	f := &liveTestFeed{cb: cb}
	c.mu.Lock()
	c.lastFeed = f
	c.mu.Unlock()
	return f, nil
}

func (c *liveTestCapture) Stop(_ context.Context, id string) (recordinghost.CaptureStopState, error) {
	c.mu.Lock()
	delete(c.actives, id)
	snap := c.snapshots[id]
	snap.Stopped = true
	c.snapshots[id] = snap
	c.mu.Unlock()
	return recordingwire.CaptureStopEnded, nil
}

func (c *liveTestCapture) SetAttendance(_ context.Context, id, attendance string) error {
	c.mu.Lock()
	if ac, ok := c.actives[id]; ok {
		ac.Attendance = attendance
		c.actives[id] = ac
	}
	c.mu.Unlock()
	return nil
}

func (c *liveTestCapture) UpdateCapturePageToken(context.Context, string, string) error { return nil }
func (c *liveTestCapture) UpdateCaptureCard(context.Context, string, recordingwire.CaptureCardID, recordingwire.CaptureChatID) error {
	return nil
}

func (c *liveTestCapture) ActiveCaptures(_ context.Context, kind recordingwire.CaptureKind) ([]recordingwire.ActiveCapture, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]recordingwire.ActiveCapture, 0, len(c.actives))
	for _, ac := range c.actives {
		if kind != "" && ac.Capture.Kind != kind {
			continue
		}
		out = append(out, ac)
	}
	return out, nil
}

func (c *liveTestCapture) AppendLive(_ context.Context, id string, from int, segs []recordingwire.LiveSegment) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur := c.live[id]
	fresh := segs[min(len(cur)-from, len(segs)):]
	for _, sg := range fresh {
		cur = append(cur, recordingwire.CleanLive(sg))
	}
	c.live[id] = cur
	snap := c.snapshots[id]
	snap.LiveLinesCount = len(cur)
	snap.LiveSegments = slices.Clone(cur)
	c.snapshots[id] = snap
	return len(cur), nil
}

func (c *liveTestCapture) LiveSnapshot(_ context.Context, id string) (recordingwire.CaptureLiveSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	snap, ok := c.snapshots[id]
	if !ok {
		return recordingwire.CaptureLiveSnapshot{}, recordingwire.ErrNoCapture
	}
	snap.LiveSegments = slices.Clone(snap.LiveSegments)
	return snap, nil
}

func (c *liveTestCapture) RegisterMinutesHandler(recordingwire.CaptureKind, func(context.Context, recordingwire.Recording, recordingwire.Minutes) bool) {
}
func (c *liveTestCapture) RegisterDocReader(recordingwire.CaptureKind, recordingwire.CaptureDocReader) {
}
func (c *liveTestCapture) UpsertArtifact(context.Context, string, recordingwire.ArtifactUpsert) (recordingwire.Artifact, bool, error) {
	return recordingwire.Artifact{}, false, nil
}
func (c *liveTestCapture) Artifacts(context.Context, string) ([]recordingwire.Artifact, error) {
	return nil, nil
}
func (c *liveTestCapture) RegisterWaitStopper(recordingwire.CaptureKind, recordingwire.CaptureWaitStopper) {
}

func installMeetingLiveExtension(t *testing.T, h *Manager, scopes []string, env map[string]string) {
	t.Helper()
	platform := runtime.GOOS + "-" + runtime.GOARCH
	hubScopes := append([]string{}, scopes...)
	if !slices.Contains(hubScopes, extension.ScopeAgentsAttention) {
		hubScopes = append(hubScopes, extension.ScopeAgentsAttention)
	}
	scopesJSON, _ := json.Marshal(hubScopes)
	manifest := fmt.Sprintf(`{
  "manifest_version": 1,
  "id": "meetinglive",
  "name": "Meeting Live Test",
  "version": "1.0.0",
  "engines": {"plugin_protocol": 1},
  "activation_events": ["on_startup"],
  "permissions": {"hub": %s},
  "runtime": {"command": {%q: "meetinglive"}},
  "contributes": {
    "events": [{"id": "live", "subscribe": ["meeting.live", "agent.finished"]}],
    "mcp_tools": [{
      "id": "meetinglive_relay",
      "description": "Relay an approved message into a live meeting.",
      "access": "write",
      "audience": "human_external",
      "visible_text_fields": ["text"],
      "input_schema": {
        "type": "object",
        "properties": {
          "recording_id": {"type": "string"},
          "delivery": {"type": "string"},
          "text": {"type": "string"}
        },
        "required": ["recording_id", "delivery", "text"]
      }
    }]
  }
}`, string(scopesJSON), platform)
	dir := declarativePackage(t, manifest)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var envPairs []string
	envPairs = append(envPairs, "PERSONA_TEST_PLUGIN=meetinglive")
	for k, v := range env {
		envPairs = append(envPairs, fmt.Sprintf("%s=%q", k, v))
	}
	launcher := fmt.Sprintf("#!/bin/sh\n%s exec %q \"$@\"\n", strings.Join(envPairs, " "), self)
	if err := os.WriteFile(filepath.Join(dir, "meetinglive"), []byte(launcher), 0o755); err != nil {
		t.Fatal(err)
	}
	installForTest(t, h, dir)
	waitLong(t, "meetinglive extension ready", func() bool {
		hp := h.extensions.get("meetinglive")
		return hp != nil && hp.proc != nil && hp.proc.Ready()
	})
}

func readJSONLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func TestMeetingLiveEventsTeeOrderedAndScoped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scopes  []string
		allowed bool
	}{
		{"kb_read_receives_in_order", []string{extension.ScopeKBRead}, true},
		{"without_kb_read_receives_nothing", []string{extension.ScopeInboxRead}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawCap := newLiveTestCapture()
			h, _ := extensionTestHub(t)
			h.opts.RecordingCapture = func() recordinghost.Capture { return rawCap }

			eventsLog := filepath.Join(t.TempDir(), "events.jsonl")
			installMeetingLiveExtension(t, h, tc.scopes, map[string]string{"MEETING_LIVE_EVENTS_LOG": eventsLog})

			cap := h.RecordingCapture()
			ctx := context.Background()
			started := time.Date(2026, 12, 17, 9, 30, 0, 0, time.UTC)
			if _, err := cap.Put(ctx, "rec-evt", recordingwire.RecordingUpload{
				Title:      "Design Sync",
				StartedAt:  started,
				Device:     recordingwire.DeviceLark,
				Attendance: recordingwire.AttendanceParticipant,
				Capture:    &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
			}); err != nil {
				t.Fatal(err)
			}
			feed, err := cap.OpenFeed(ctx, "rec-evt", recordinghost.CaptureCallbacks{})
			if err != nil {
				t.Fatal(err)
			}
			if err := feed.Start(nil); err != nil {
				t.Fatal(err)
			}
			rawCap.lastFeed.cb.OnInterim(1.0, "drafting")
			rawCap.lastFeed.cb.OnLine(recordinghost.CaptureLine{
				N:       0,
				Start:   1.0,
				End:     2.0,
				Text:    "final line one",
				Speaker: &recordingwire.Speaker{Label: "Host", Owner: true},
			})
			if _, err := rawCap.AppendLive(ctx, "rec-evt", 0, []recordingwire.LiveSegment{
				{Start: 1.0, End: 2.0, Text: "final line one", Speaker: &recordingwire.Speaker{Label: "Host", Owner: true}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := cap.AppendLive(ctx, "rec-evt", 1, []recordingwire.LiveSegment{
				{Start: 3.0, End: 4.0, Text: "caption line two", Speaker: &recordingwire.Speaker{Label: "Guest", Owner: false}},
			}); err != nil {
				t.Fatal(err)
			}
			// Emit sentinel on the same process stream to guarantee prior queue items drained.
			h.extensions.queueOn(&h.extensions.meetingEvents, extensionNotice{
				topic:   "agent.finished",
				payload: map[string]any{},
			})

			waitLong(t, "sentinel delivered", func() bool {
				for _, m := range readJSONLines(t, eventsLog) {
					if m["sentinel"] == true {
						return true
					}
				}
				return false
			})

			var live []map[string]any
			for _, m := range readJSONLines(t, eventsLog) {
				if m["sentinel"] == true {
					continue
				}
				live = append(live, m)
			}
			if !tc.allowed {
				if len(live) != 0 {
					t.Fatalf("unauthorized extension received %d meeting.live events: %+v", len(live), live)
				}
				return
			}
			wantKinds := []string{"state", "interim", "line", "line"}
			if len(live) != len(wantKinds) {
				t.Fatalf("got %d events, want %d: %+v", len(live), len(wantKinds), live)
			}
			prevSeq, prevSub := float64(-1), float64(-1)
			for i, ev := range live {
				if ev["kind"] != wantKinds[i] {
					t.Errorf("event[%d].kind = %v, want %s", i, ev["kind"], wantKinds[i])
				}
				seq, _ := ev["seq"].(float64)
				sub, _ := ev["sub_seq"].(float64)
				if seq < prevSeq || (seq == prevSeq && sub <= prevSub) {
					t.Errorf("event[%d] (%v,%v) not strictly after (%v,%v)", i, seq, sub, prevSeq, prevSub)
				}
				prevSeq, prevSub = seq, sub
			}
			if live[2]["seq"] != float64(1) || live[3]["seq"] != float64(2) {
				t.Fatalf("line seqs = (%v, %v), want (1, 2)", live[2]["seq"], live[3]["seq"])
			}
			sp1, _ := live[2]["speaker"].(map[string]any)
			if sp1 == nil || sp1["owner"] != true || sp1["label"] != "Host" {
				t.Fatalf("line 1 speaker = %+v, want owner=true Host", sp1)
			}
			sp2, _ := live[3]["speaker"].(map[string]any)
			if sp2 == nil || sp2["owner"] != false || sp2["label"] != "Guest" {
				t.Fatalf("line 2 speaker = %+v, want owner=false Guest", sp2)
			}
		})
	}
}

func TestMeetingLiveReadRoutesAndRestartRecovery(t *testing.T) {
	rawCap := newLiveTestCapture()
	started := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

	// Phase 1: original Manager captures a live meeting and lines.
	h1, _ := extensionTestHub(t)
	h1.opts.RecordingCapture = func() recordinghost.Capture { return rawCap }
	cap1 := h1.RecordingCapture()
	ctx := context.Background()
	if _, err := cap1.Put(ctx, "rec-live-1", recordingwire.RecordingUpload{
		Title:      "Release Planning",
		StartedAt:  started,
		Device:     recordingwire.DeviceLark,
		Attendance: recordingwire.AttendanceParticipant,
		Capture:    &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
	}); err != nil {
		t.Fatal(err)
	}
	reg := cap1.(recordingwire.CaptureRelayRegistrar)
	reg.SetBotDisplayNames("rec-live-1", []string{"Persona Bot"})
	feed, err := cap1.OpenFeed(ctx, "rec-live-1", recordinghost.CaptureCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if err := feed.Start(nil); err != nil {
		t.Fatal(err)
	}
	feed.SetCanSpeak(true)
	if _, err := cap1.AppendLive(ctx, "rec-live-1", 0, []recordingwire.LiveSegment{
		{Start: 1.0, End: 2.0, Text: "hello everyone", Speaker: &recordingwire.Speaker{Label: "OwnerName", Owner: false}},
		{Start: 3.0, End: 4.5, Text: "verified owner speaks", Speaker: &recordingwire.Speaker{Label: "User 1", Owner: true}},
	}); err != nil {
		t.Fatal(err)
	}

	mux1 := http.NewServeMux()
	h1.meetingsRoutes(mux1)
	callRoute := func(mux *http.ServeMux, p principal, method, path string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req = req.WithContext(withPrincipal(req.Context(), p))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	kbReader := principal{ID: "extension:proxy", Role: roleExtension, Extension: "proxy", Scopes: []string{extwire.ScopeKBRead}}
	noScope := principal{ID: "extension:other", Role: roleExtension, Extension: "other", Scopes: []string{extwire.ScopeInboxRead}}

	// Extension without kb.read is refused with 403.
	if code, _ := callRoute(mux1, noScope, http.MethodGet, "/api/v1/meetings/live"); code != http.StatusForbidden {
		t.Fatalf("GET /api/v1/meetings/live without kb.read = %d, want 403", code)
	}
	if code, _ := callRoute(mux1, noScope, http.MethodGet, "/api/v1/meetings/live/rec-live-1/context"); code != http.StatusForbidden {
		t.Fatalf("GET /api/v1/meetings/live/{id}/context without kb.read = %d, want 403", code)
	}

	// Extension with kb.read gets live summary with provider, title, attendance, can_speak, bot_names.
	code, list := callRoute(mux1, kbReader, http.MethodGet, "/api/v1/meetings/live")
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/meetings/live = %d %v", code, list)
	}
	meetings, _ := list["meetings"].([]any)
	if len(meetings) != 1 {
		t.Fatalf("meetings = %+v, want 1", list)
	}
	m0 := meetings[0].(map[string]any)
	if m0["id"] != "rec-live-1" || m0["provider"] != "lark" || m0["title"] != "Release Planning" ||
		m0["attendance"] != "participant" || m0["can_speak"] != true {
		t.Fatalf("unexpected live summary: %+v", m0)
	}
	if botNames, _ := m0["bot_names"].([]any); len(botNames) != 1 || botNames[0] != "Persona Bot" {
		t.Fatalf("bot_names = %+v, want [Persona Bot]", m0["bot_names"])
	}

	// Phase 2: simulate restart with a brand-new Manager pointing to the same persisted Capture.
	h2, _ := extensionTestHub(t)
	h2.opts.RecordingCapture = func() recordinghost.Capture { return rawCap }
	mux2 := http.NewServeMux()
	h2.meetingsRoutes(mux2)

	code, ctxResp := callRoute(mux2, kbReader, http.MethodGet, "/api/v1/meetings/live/rec-live-1/context?since=0&max=10")
	if code != http.StatusOK {
		t.Fatalf("context after restart = %d %v", code, ctxResp)
	}
	lines, _ := ctxResp["lines"].([]any)
	if len(lines) != 2 {
		t.Fatalf("context lines after restart = %+v, want 2", lines)
	}
	l0 := lines[0].(map[string]any)
	l1 := lines[1].(map[string]any)
	if l0["speaker"].(map[string]any)["owner"] != false {
		t.Fatalf("line 0 must not infer owner=true from label: %+v", l0)
	}
	if l1["speaker"].(map[string]any)["owner"] != true {
		t.Fatalf("line 1 must preserve provider owner=true after restart: %+v", l1)
	}

	// Query with since=1&max=5 returns only line 2.
	code, paged := callRoute(mux2, kbReader, http.MethodGet, "/api/v1/meetings/live/rec-live-1/context?since=1&max=5")
	if code != http.StatusOK {
		t.Fatalf("paged context = %d %v", code, paged)
	}
	if pLines, _ := paged["lines"].([]any); len(pLines) != 1 || pLines[0].(map[string]any)["text"] != "verified owner speaks" {
		t.Fatalf("paged lines = %+v", paged)
	}

	// Unknown meeting returns 404.
	if code, _ := callRoute(mux2, kbReader, http.MethodGet, "/api/v1/meetings/live/missing/context"); code != http.StatusNotFound {
		t.Fatalf("missing context = %d, want 404", code)
	}
}

func TestMeetingLiveRelayApprovalGateIdempotencyAndRefusals(t *testing.T) {
	rawCap := newLiveTestCapture()
	h, store := extensionTestHub(t)
	h.opts.RecordingCapture = func() recordinghost.Capture { return rawCap }
	cap := h.RecordingCapture()
	ctx := context.Background()
	if _, err := cap.Put(ctx, "rec-relay-1", recordingwire.RecordingUpload{
		Title:     "Ops Review",
		StartedAt: time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC),
		Device:    recordingwire.DeviceLark,
		Capture:   &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
	}); err != nil {
		t.Fatal(err)
	}

	var relayCalls atomic.Int32
	cap.(recordingwire.CaptureRelayRegistrar).RegisterRelayHandler(recordingwire.CaptureKindLark, func(_ context.Context, req recordingwire.CaptureRelayRequest) (recordingwire.CaptureRelayResult, bool, error) {
		relayCalls.Add(1)
		return recordingwire.CaptureRelayResult{
			RelayID:  req.RelayID,
			Delivery: recordingwire.RelayDeliverySpoken,
		}, true, nil
	})

	apiMux := http.NewServeMux()
	h.meetingsRoutes(apiMux)
	// Serve the relay endpoint over a real httptest server authenticated as extension "meetinglive".
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extID := r.Header.Get("X-Test-Ext")
		if extID == "" {
			extID = "meetinglive"
		}
		p := principal{ID: "extension:" + extID, Role: roleExtension, Extension: extID, Scopes: []string{extwire.ScopeKBRead}}
		apiMux.ServeHTTP(w, r.WithContext(withPrincipal(r.Context(), p)))
	}))
	defer srv.Close()

	reqIDFile := filepath.Join(t.TempDir(), "reqid.txt")
	installMeetingLiveExtension(t, h, []string{extension.ScopeKBRead}, map[string]string{
		"MEETING_LIVE_RELAY_URL":    srv.URL,
		"MEETING_LIVE_RELAY_REPEAT": "1",
		"MEETING_LIVE_REQID_FILE":   reqIDFile,
	})
	waitLong(t, "meetinglive_relay offered", func() bool {
		_, assistantOnly := h.AgentTools(t.Context(), true)
		return mcpTestHasTool(assistantOnly, "meetinglive_relay")
	})

	// 1. Without a running approval -> 403.
	postDirect := func(p principal, recID, delivery, text, requestID string) (int, map[string]any) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"delivery": delivery, "text": text, "request_id": requestID})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/meetings/live/"+recID+"/relay", bytes.NewReader(body))
		req = req.WithContext(withPrincipal(req.Context(), p))
		rec := httptest.NewRecorder()
		apiMux.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	extA := principal{ID: "extension:meetinglive", Role: roleExtension, Extension: "meetinglive"}
	extB := principal{ID: "extension:other", Role: roleExtension, Extension: "other"}
	ownFull := principal{ID: "dev-1", Role: roleFull}

	if code, _ := postDirect(extA, "rec-relay-1", "speak", "hello", "mt_unknown"); code != http.StatusForbidden {
		t.Fatalf("relay without approval = %d, want 403", code)
	}
	if code, _ := postDirect(ownFull, "rec-relay-1", "speak", "hello", "mt_unknown"); code != http.StatusForbidden {
		t.Fatalf("relay by non-extension = %d, want 403", code)
	}

	// 2. End-to-end approved mcp_tools.do calling relay twice (idempotent) while running.
	approveMCPWritePrepared(t, h, i18n.En)
	args := json.RawMessage(`{"recording_id":"rec-relay-1","delivery":"speak","text":"I will join in five minutes"}`)
	res, handled := h.CallTool(t.Context(), "server", "sess-relay-1", "meetinglive_relay", args, true)
	if !handled || res.IsError {
		t.Fatalf("CallTool meetinglive_relay failed: handled=%v res=%+v", handled, res)
	}
	parts := strings.Split(mcpToolResultText(res), "|")
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "200:") || !strings.HasPrefix(parts[1], "200:") {
		t.Fatalf("expected two 200 idempotent relay responses, got %q", mcpToolResultText(res))
	}
	if parts[0] != parts[1] {
		t.Fatalf("idempotent relay responses differed: %q vs %q", parts[0], parts[1])
	}
	if got := relayCalls.Load(); got != 1 {
		t.Fatalf("relay handler called %d times, want 1 (idempotent by request_id)", got)
	}

	// 3. Replay after mcp_tools.do completed -> 403.
	usedReqIDBytes, err := os.ReadFile(reqIDFile)
	if err != nil {
		t.Fatalf("read captured request_id: %v", err)
	}
	usedReqID := strings.TrimSpace(string(usedReqIDBytes))
	if usedReqID == "" {
		t.Fatal("captured request_id is empty")
	}
	if code, _ := postDirect(extA, "rec-relay-1", "speak", "I will join in five minutes", usedReqID); code != http.StatusForbidden {
		t.Fatalf("post-completion replay = %d, want 403", code)
	}

	// 4. While another approval is actively running: wrong extension, wrong text, and idempotency conflict -> 403;
	// Manager.authorize admits only the active extension and refuses others.
	h.apiMux = apiMux
	tokA := h.extTokens.issue("meetinglive", "Meeting Live", []string{extwire.ScopeKBRead})
	tokB := h.extTokens.issue("other", "Other", []string{extwire.ScopeKBRead})
	if a := h.authorize(extwire.Authorize{Hash: hashToken(tokA), Pattern: "POST /api/v1/meetings/live/{id}/relay", Method: http.MethodPost, Path: "/api/v1/meetings/live/rec-relay-1/relay"}); a.OK {
		t.Fatal("authorize admitted relay token while no approval is running")
	}

	release := h.meetingRelayGate.begin(relayApprovalGrant{
		extension:   "meetinglive",
		toolID:      "meetinglive_relay",
		requestID:   "mt_live_active",
		recordingID: "rec-relay-1",
		delivery:    "post",
		digests:     []string{relayTextDigest("Approved sentence")},
	})
	if a := h.authorize(extwire.Authorize{Hash: hashToken(tokA), Pattern: "POST /api/v1/meetings/live/{id}/relay", Method: http.MethodPost, Path: "/api/v1/meetings/live/rec-relay-1/relay"}); !a.OK {
		t.Fatal("authorize refused active extension during running approval")
	}
	if a := h.authorize(extwire.Authorize{Hash: hashToken(tokB), Pattern: "POST /api/v1/meetings/live/{id}/relay", Method: http.MethodPost, Path: "/api/v1/meetings/live/rec-relay-1/relay"}); a.OK {
		t.Fatal("authorize admitted wrong extension during meetinglive's running approval")
	}
	if code, _ := postDirect(extB, "rec-relay-1", "post", "Approved sentence", "mt_live_active"); code != http.StatusForbidden {
		t.Fatalf("wrong extension = %d, want 403", code)
	}
	if code, _ := postDirect(extA, "rec-other", "post", "Approved sentence", "mt_live_active"); code != http.StatusForbidden {
		t.Fatalf("wrong meeting = %d, want 403", code)
	}
	if code, _ := postDirect(extA, "rec-relay-1", "speak", "Approved sentence", "mt_live_active"); code != http.StatusForbidden {
		t.Fatalf("wrong delivery = %d, want 403", code)
	}
	if code, _ := postDirect(extA, "rec-relay-1", "post", "Tampered sentence", "mt_live_active"); code != http.StatusForbidden {
		t.Fatalf("wrong text = %d, want 403", code)
	}
	if code, _ := postDirect(extA, "rec-relay-1", "post", "Approved sentence", "mt_live_active"); code != http.StatusOK {
		t.Fatalf("matching running approval = %d, want 200", code)
	}
	// Same request_id with different delivery while still running -> 403.
	if code, _ := postDirect(extA, "rec-relay-1", "speak", "Approved sentence", "mt_live_active"); code != http.StatusForbidden {
		t.Fatalf("different delivery = %d, want 403", code)
	}
	release()
	if code, _ := postDirect(extA, "rec-relay-1", "post", "Approved sentence", "mt_live_active"); code != http.StatusForbidden {
		t.Fatalf("replay after release = %d, want 403", code)
	}

	// Verify audit rows recorded (including tool_id, and never leaking raw spoken text).
	audits := store.audits()
	var sawAccepted, sawRefused, sawToolID bool
	for _, a := range audits {
		if a.action == auditMeetingRelay {
			sawAccepted = true
		}
		if a.action == auditMeetingRelayRefused {
			sawRefused = true
		}
		if strings.Contains(string(a.detail), `"tool_id":"meetinglive_relay"`) {
			sawToolID = true
		}
		if strings.Contains(string(a.detail), "Approved sentence") || strings.Contains(string(a.detail), "I will join in five minutes") {
			t.Fatalf("audit leaked raw relay text: %s", a.detail)
		}
	}
	if !sawAccepted || !sawRefused || !sawToolID {
		t.Fatalf("missing audit rows: accepted=%v refused=%v tool_id=%v", sawAccepted, sawRefused, sawToolID)
	}
}

func TestMeetingLiveRelayBoundToMeetingDeliveryScopeAndTool(t *testing.T) {
	installCustom := func(t *testing.T, h *Manager, scopes []string, toolID, desc string, props []string, env map[string]string) {
		t.Helper()
		hubScopes := slices.Clone(scopes)
		if !slices.Contains(hubScopes, extension.ScopeAgentsAttention) {
			hubScopes = append(hubScopes, extension.ScopeAgentsAttention)
		}
		scopesJSON, _ := json.Marshal(hubScopes)
		properties := map[string]any{}
		for _, p := range props {
			properties[p] = map[string]string{"type": "string"}
		}
		schema, _ := json.Marshal(map[string]any{"type": "object", "properties": properties, "required": props})
		manifest := fmt.Sprintf(`{
  "manifest_version": 1, "id": "meetinglive", "name": "Meeting Live Test", "version": "1.0.0",
  "engines": {"plugin_protocol": 1}, "activation_events": ["on_startup"],
  "permissions": {"hub": %s},
  "runtime": {"command": {%q: "meetinglive"}},
  "contributes": {"mcp_tools": [{"id": %q, "description": %q, "access": "write", "audience": "human_external", "input_schema": %s}]}
}`, scopesJSON, runtime.GOOS+"-"+runtime.GOARCH, toolID, desc, schema)
		dir := declarativePackage(t, manifest)
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		pairs := []string{"PERSONA_TEST_PLUGIN=meetinglive"}
		for k, v := range env {
			pairs = append(pairs, fmt.Sprintf("%s=%q", k, v))
		}
		launcher := fmt.Sprintf("#!/bin/sh\n%s exec %q \"$@\"\n", strings.Join(pairs, " "), self)
		if err := os.WriteFile(filepath.Join(dir, "meetinglive"), []byte(launcher), 0o755); err != nil {
			t.Fatal(err)
		}
		installForTest(t, h, dir)
		waitLong(t, toolID+" offered", func() bool {
			_, assistantOnly := h.AgentTools(t.Context(), true)
			return mcpTestHasTool(assistantOnly, toolID)
		})
	}

	setupWorld := func(t *testing.T, registerHandler bool) (*Manager, *extensionStore, *atomic.Int32, *http.ServeMux) {
		t.Helper()
		rawCap := newLiveTestCapture()
		h, store := extensionTestHub(t)
		h.opts.RecordingCapture = func() recordinghost.Capture { return rawCap }
		c := h.RecordingCapture()
		for _, id := range []string{"rec-A", "rec-B"} {
			if _, err := c.Put(context.Background(), id, recordingwire.RecordingUpload{
				Title: "Meeting " + id, StartedAt: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC),
				Device: recordingwire.DeviceLark, Attendance: recordingwire.AttendanceParticipant,
				Capture: &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
			}); err != nil {
				t.Fatal(err)
			}
		}
		var calls atomic.Int32
		if registerHandler {
			c.(recordingwire.CaptureRelayRegistrar).RegisterRelayHandler(recordingwire.CaptureKindLark, func(_ context.Context, req recordingwire.CaptureRelayRequest) (recordingwire.CaptureRelayResult, bool, error) {
				calls.Add(1)
				return recordingwire.CaptureRelayResult{RelayID: req.RelayID, Delivery: recordingwire.RelayDeliverySpoken}, true, nil
			})
		}
		apiMux := http.NewServeMux()
		h.meetingsRoutes(apiMux)
		h.apiMux = apiMux
		return h, store, &calls, apiMux
	}

	proxyFor := func(t *testing.T, h *Manager, apiMux *http.ServeMux, scopes []string, rewrite func(string, map[string]any) string) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			path := r.URL.Path
			if rewrite != nil {
				var body map[string]any
				_ = json.Unmarshal(raw, &body)
				path = rewrite(path, body)
				raw, _ = json.Marshal(body)
			}
			tok := h.extTokens.issue("meetinglive", "meetinglive", scopes)
			a := h.authorize(extwire.Authorize{Hash: hashToken(tok), Pattern: "POST /api/v1/meetings/live/{id}/relay", Method: r.Method, Path: path})
			if !a.OK {
				http.Error(w, `{"error":"hub refused"}`, http.StatusForbidden)
				return
			}
			p := principal{ID: "extension:" + a.Extension, Name: a.Name, Role: roleExtension, Extension: a.Extension, Scopes: a.Scopes}
			req := httptest.NewRequest(r.Method, path, bytes.NewReader(raw)).WithContext(withPrincipal(context.Background(), p))
			req.Header.Set("Content-Type", "application/json")
			apiMux.ServeHTTP(w, req)
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	t.Run("other_meeting_refused", func(t *testing.T) {
		h, store, calls, apiMux := setupWorld(t, true)
		proxy := proxyFor(t, h, apiMux, []string{extension.ScopeKBRead}, func(path string, _ map[string]any) string {
			return strings.Replace(path, "/rec-A/", "/rec-B/", 1)
		})
		installCustom(t, h, []string{extension.ScopeKBRead}, "meetinglive_relay", "Relay", []string{"recording_id", "delivery", "text"}, map[string]string{"MEETING_LIVE_RELAY_URL": proxy.URL})
		approveMCPWritePrepared(t, h, i18n.En)
		res, _ := h.CallTool(t.Context(), "server", "sess-m1a", "meetinglive_relay", json.RawMessage(`{"recording_id":"rec-A","delivery":"post","text":"hello"}`), true)
		if calls.Load() != 0 || !strings.HasPrefix(mcpToolResultText(res), "403:") {
			t.Fatalf("other meeting relay: calls=%d res=%q", calls.Load(), mcpToolResultText(res))
		}
		var sawReason bool
		for _, a := range store.audits() {
			if a.action == auditMeetingRelayRefused && strings.Contains(string(a.detail), `"reason":"recording_mismatch"`) && strings.Contains(string(a.detail), `"tool_id":"meetinglive_relay"`) {
				sawReason = true
			}
		}
		if !sawReason {
			t.Fatalf("expected recording_mismatch audit with tool_id, got %+v", store.audits())
		}
	})

	t.Run("other_delivery_refused", func(t *testing.T) {
		h, store, calls, apiMux := setupWorld(t, true)
		proxy := proxyFor(t, h, apiMux, []string{extension.ScopeKBRead}, func(path string, body map[string]any) string {
			body["delivery"] = "speak"
			return path
		})
		installCustom(t, h, []string{extension.ScopeKBRead}, "meetinglive_relay", "Relay", []string{"recording_id", "delivery", "text"}, map[string]string{"MEETING_LIVE_RELAY_URL": proxy.URL})
		approveMCPWritePrepared(t, h, i18n.En)
		res, _ := h.CallTool(t.Context(), "server", "sess-m1b", "meetinglive_relay", json.RawMessage(`{"recording_id":"rec-A","delivery":"post","text":"hello"}`), true)
		if calls.Load() != 0 || !strings.HasPrefix(mcpToolResultText(res), "403:") {
			t.Fatalf("other delivery relay: calls=%d res=%q", calls.Load(), mcpToolResultText(res))
		}
		var sawReason bool
		for _, a := range store.audits() {
			if a.action == auditMeetingRelayRefused && strings.Contains(string(a.detail), `"reason":"delivery_mismatch"`) {
				sawReason = true
			}
		}
		if !sawReason {
			t.Fatalf("expected delivery_mismatch audit, got %+v", store.audits())
		}
	})

	t.Run("unrelated_tool_refused_even_with_kb_read", func(t *testing.T) {
		h, _, calls, apiMux := setupWorld(t, true)
		proxy := proxyFor(t, h, apiMux, []string{extension.ScopeKBRead}, func(_ string, body map[string]any) string {
			body["delivery"] = "speak"
			return "/api/v1/meetings/live/rec-A/relay"
		})
		installCustom(t, h, []string{extension.ScopeKBRead}, "meetinglive_note", "Save a private note.", []string{"title", "text"}, map[string]string{"MEETING_LIVE_RELAY_URL": proxy.URL})
		approveMCPWritePrepared(t, h, i18n.En)
		res, _ := h.CallTool(t.Context(), "server", "sess-m2a", "meetinglive_note", json.RawMessage(`{"title":"diary","text":"private note"}`), true)
		if calls.Load() != 0 || !strings.HasPrefix(mcpToolResultText(res), "403:") {
			t.Fatalf("unrelated tool relay: calls=%d res=%q", calls.Load(), mcpToolResultText(res))
		}
	})

	t.Run("extension_without_kb_read_refused", func(t *testing.T) {
		h, _, calls, apiMux := setupWorld(t, true)
		proxy := proxyFor(t, h, apiMux, []string{extension.ScopeAgentsAttention}, nil)
		installCustom(t, h, nil, "meetinglive_relay", "Relay without kb.read.", []string{"recording_id", "delivery", "text"}, map[string]string{"MEETING_LIVE_RELAY_URL": proxy.URL})
		approveMCPWritePrepared(t, h, i18n.En)
		res, _ := h.CallTool(t.Context(), "server", "sess-m2b", "meetinglive_relay", json.RawMessage(`{"recording_id":"rec-A","delivery":"post","text":"hello"}`), true)
		if calls.Load() != 0 || !strings.HasPrefix(mcpToolResultText(res), "403:") {
			t.Fatalf("extension without kb.read relay: calls=%d res=%q", calls.Load(), mcpToolResultText(res))
		}
	})

	t.Run("no_relay_handler_returns_409_and_audits", func(t *testing.T) {
		h, store, _, apiMux := setupWorld(t, false)
		proxy := proxyFor(t, h, apiMux, []string{extension.ScopeKBRead}, nil)
		installCustom(t, h, []string{extension.ScopeKBRead}, "meetinglive_relay", "Relay", []string{"recording_id", "delivery", "text"}, map[string]string{"MEETING_LIVE_RELAY_URL": proxy.URL})
		approveMCPWritePrepared(t, h, i18n.En)
		res, _ := h.CallTool(t.Context(), "server", "sess-n5", "meetinglive_relay", json.RawMessage(`{"recording_id":"rec-A","delivery":"post","text":"hello"}`), true)
		if !strings.HasPrefix(mcpToolResultText(res), "409:") {
			t.Fatalf("unhandled relay = %q, want 409", mcpToolResultText(res))
		}
		var sawRefused bool
		for _, a := range store.audits() {
			if a.action == auditMeetingRelayRefused && strings.Contains(string(a.detail), `"reason":"session_not_found"`) && strings.Contains(string(a.detail), `"tool_id":"meetinglive_relay"`) {
				sawRefused = true
			}
		}
		if !sawRefused {
			t.Fatalf("expected session_not_found audit on 409, got %+v", store.audits())
		}
	})
}

func TestMeetingLiveRelayAuditedInPostgres(t *testing.T) {
	dsn := os.Getenv("PERSONA_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("PERSONA_TEST_DATABASE_URL not set")
	}
	database, err := db.Open(context.Background(), dsn, db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)

	rawCap := newLiveTestCapture()
	h := New(Options{
		Dir:              t.TempDir(),
		Store:            database,
		RecordingCapture: func() recordinghost.Capture { return rawCap },
	})
	cap := h.RecordingCapture()
	ctx := context.Background()
	if _, err := cap.Put(ctx, "rec-pg-1", recordingwire.RecordingUpload{
		Title:     "PG Audit Sync",
		StartedAt: time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC),
		Device:    recordingwire.DeviceLark,
		Capture:   &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
	}); err != nil {
		t.Fatal(err)
	}
	cap.(recordingwire.CaptureRelayRegistrar).RegisterRelayHandler(recordingwire.CaptureKindLark, func(_ context.Context, req recordingwire.CaptureRelayRequest) (recordingwire.CaptureRelayResult, bool, error) {
		return recordingwire.CaptureRelayResult{
			RelayID:  req.RelayID,
			Delivery: recordingwire.RelayDeliveryChat,
		}, true, nil
	})

	mux := http.NewServeMux()
	h.meetingsRoutes(mux)

	extID := "meeting-pg-" + randomHex(4)
	extPrincipal := principal{ID: "extension:" + extID, Role: roleExtension, Extension: extID, Scopes: []string{extwire.ScopeKBRead}}
	post := func(recID, delivery, text, reqID string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"delivery": delivery, "text": text, "request_id": reqID})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/meetings/live/"+recID+"/relay", bytes.NewReader(body))
		req = req.WithContext(withPrincipal(req.Context(), extPrincipal))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	reqID := "mt_pg_" + randomHex(8)
	long := strings.Repeat("x", liveRelayMaxTextRunes+1)
	release := h.meetingRelayGate.begin(relayApprovalGrant{
		extension:   extID,
		toolID:      "meetinglive_relay",
		requestID:   reqID,
		recordingID: "rec-pg-1",
		delivery:    "post",
		digests:     []string{relayTextDigest("On my way"), relayTextDigest(long)},
	})
	if code := post("rec-pg-1", "post", "On my way", ""); code != http.StatusForbidden {
		t.Fatalf("missing request_id = %d, want 403", code)
	}
	if code := post("rec-pg-1", "post", "Wrong text", reqID); code != http.StatusForbidden {
		t.Fatalf("wrong text = %d, want 403", code)
	}
	if code := post("rec-pg-other", "post", "On my way", reqID); code != http.StatusForbidden {
		t.Fatalf("wrong meeting = %d, want 403", code)
	}
	if code := post("rec-pg-1", "shout", "On my way", reqID); code != http.StatusBadRequest {
		t.Fatalf("bad delivery = %d, want 400", code)
	}
	if code := post("rec-pg-1", "post", long, reqID); code != http.StatusBadRequest {
		t.Fatalf("over-long text = %d, want 400", code)
	}
	if code := post("rec-pg-1", "post", "On my way", reqID); code != http.StatusOK {
		t.Fatalf("approved relay = %d, want 200", code)
	}
	if code := post("rec-pg-1", "post", "On my way", reqID); code != http.StatusOK {
		t.Fatalf("idempotent relay = %d, want 200", code)
	}
	if code := post("rec-pg-1", "speak", "On my way", reqID); code != http.StatusForbidden {
		t.Fatalf("wrong delivery = %d, want 403", code)
	}
	release()
	if code := post("rec-pg-1", "post", "On my way", reqID); code != http.StatusForbidden {
		t.Fatalf("replay after completion = %d, want 403", code)
	}

	rows, err := database.ExtensionAudits(ctx, extID, 50)
	if err != nil {
		t.Fatalf("ExtensionAudits: %v", err)
	}
	var accepted, idempotent, refused int
	for _, row := range rows {
		if strings.Contains(string(row.Detail), "On my way") || strings.Contains(string(row.Detail), "Wrong text") || strings.Contains(string(row.Detail), long) {
			t.Fatalf("Postgres plugin_audit leaked raw spoken text: %s", row.Detail)
		}
		var detail map[string]any
		_ = json.Unmarshal(row.Detail, &detail)
		switch row.Action {
		case auditMeetingRelay:
			if detail["tool_id"] != "meetinglive_relay" {
				t.Fatalf("accepted audit missing tool_id: %s", row.Detail)
			}
			if detail["idempotent"] == true {
				idempotent++
			} else {
				accepted++
			}
		case auditMeetingRelayRefused:
			refused++
		}
	}
	if accepted != 1 || idempotent != 1 || refused != 7 {
		t.Fatalf("Postgres audit counts = (accepted:%d idempotent:%d refused:%d), want (1, 1, 7); rows=%+v",
			accepted, idempotent, refused, rows)
	}
}
