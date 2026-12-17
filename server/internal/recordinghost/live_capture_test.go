package recordinghost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/kbwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

type fakeCaptureFeed struct {
	mu       sync.Mutex
	cb       CaptureCallbacks
	canSpeak bool
	ended    bool
	closed   bool
}

func (f *fakeCaptureFeed) Start(*recordingwire.Timeline) error { return nil }
func (f *fakeCaptureFeed) Audio([]byte) error                  { return nil }
func (f *fakeCaptureFeed) Seek(float64) error                  { return nil }
func (f *fakeCaptureFeed) Role(float64, string) error          { return nil }
func (f *fakeCaptureFeed) Speaking(bool, float64, string) error {
	return nil
}
func (f *fakeCaptureFeed) SetCanSpeak(v bool) {
	f.mu.Lock()
	f.canSpeak = v
	f.mu.Unlock()
}
func (f *fakeCaptureFeed) SetSpeakUnavailable(recordingwire.SpeakUnavailable) {}
func (f *fakeCaptureFeed) End(float64) error {
	f.mu.Lock()
	f.ended = true
	f.mu.Unlock()
	return nil
}
func (f *fakeCaptureFeed) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}
func (f *fakeCaptureFeed) Done() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

type fakeCapture struct {
	mu        sync.Mutex
	actives   map[string]recordingwire.ActiveCapture
	snapshots map[string]recordingwire.CaptureLiveSnapshot
	live      map[string][]recordingwire.LiveSegment
	lastFeed  *fakeCaptureFeed
}

func newFakeCapture() *fakeCapture {
	return &fakeCapture{
		actives:   map[string]recordingwire.ActiveCapture{},
		snapshots: map[string]recordingwire.CaptureLiveSnapshot{},
		live:      map[string][]recordingwire.LiveSegment{},
	}
}

func (c *fakeCapture) Put(_ context.Context, id string, u recordingwire.RecordingUpload) (recordingwire.RecordingPut, error) {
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
	if len(u.Segments) > 0 {
		ac.Segments = slices.Clone(u.Segments)
	}
	c.actives[id] = ac
	snap := c.snapshots[id]
	snap.Title = u.Title
	snap.StartedAt = u.StartedAt
	c.snapshots[id] = snap
	return recordingwire.RecordingPut{Status: recordingwire.RecordingStored}, nil
}

func (c *fakeCapture) OpenFeed(_ context.Context, _ string, cb CaptureCallbacks) (CaptureFeed, error) {
	feed := &fakeCaptureFeed{cb: cb}
	c.mu.Lock()
	c.lastFeed = feed
	c.mu.Unlock()
	return feed, nil
}

func (c *fakeCapture) Stop(_ context.Context, id string) (CaptureStopState, error) {
	c.mu.Lock()
	delete(c.actives, id)
	snap := c.snapshots[id]
	snap.Stopped = true
	c.snapshots[id] = snap
	c.mu.Unlock()
	return recordingwire.CaptureStopEnded, nil
}

func (c *fakeCapture) SetAttendance(_ context.Context, id, attendance string) error {
	c.mu.Lock()
	if ac, ok := c.actives[id]; ok {
		ac.Attendance = attendance
		c.actives[id] = ac
	}
	c.mu.Unlock()
	return nil
}

func (c *fakeCapture) UpdateCapturePageToken(context.Context, string, string) error { return nil }
func (c *fakeCapture) UpdateCaptureCard(context.Context, string, recordingwire.CaptureCardID, recordingwire.CaptureChatID) error {
	return nil
}

func (c *fakeCapture) ActiveCaptures(_ context.Context, kind recordingwire.CaptureKind) ([]recordingwire.ActiveCapture, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]recordingwire.ActiveCapture, 0, len(c.actives))
	for _, ac := range c.actives {
		if kind != "" && ac.Capture.Kind != kind {
			continue
		}
		out = append(out, ac)
	}
	slices.SortFunc(out, func(a, b recordingwire.ActiveCapture) int {
		if cmp := a.StartedAt.Compare(b.StartedAt); cmp != 0 {
			return cmp
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
	return out, nil
}

func (c *fakeCapture) AppendLive(_ context.Context, id string, from int, segs []recordingwire.LiveSegment) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur := c.live[id]
	if from > len(cur) {
		return len(cur), recordingwire.LiveGapError{Next: len(cur)}
	}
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

func (c *fakeCapture) LiveSnapshot(_ context.Context, id string) (recordingwire.CaptureLiveSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	snap, ok := c.snapshots[id]
	if !ok {
		return recordingwire.CaptureLiveSnapshot{}, recordingwire.ErrNoCapture
	}
	snap.LiveSegments = slices.Clone(snap.LiveSegments)
	return snap, nil
}

func (c *fakeCapture) RegisterMinutesHandler(recordingwire.CaptureKind, func(context.Context, recordingwire.Recording, recordingwire.Minutes) bool) {
}
func (c *fakeCapture) RegisterDocReader(recordingwire.CaptureKind, recordingwire.CaptureDocReader) {}
func (c *fakeCapture) UpsertArtifact(context.Context, string, recordingwire.ArtifactUpsert) (recordingwire.Artifact, bool, error) {
	return recordingwire.Artifact{}, false, nil
}
func (c *fakeCapture) Artifacts(context.Context, string) ([]recordingwire.Artifact, error) {
	return nil, nil
}
func (c *fakeCapture) RegisterWaitStopper(recordingwire.CaptureKind, recordingwire.CaptureWaitStopper) {
}

type fakeCaptureWithOptionals struct {
	*fakeCapture
	markedID string
	askedID  string
}

func (c *fakeCaptureWithOptionals) MarkCaptureOwnerAsked(_ context.Context, id string, _ time.Time) error {
	c.markedID = id
	return nil
}

func (c *fakeCaptureWithOptionals) AskFromCaptions(_ context.Context, id, askID string, _ float64) (recordingwire.LiveAsk, error) {
	c.askedID = id + ":" + askID
	return recordingwire.LiveAsk{ID: askID, State: "answered"}, nil
}

type fakeLayer struct {
	cap Capture
}

func (l *fakeLayer) Routes(func(http.ResponseWriter, *http.Request) recordingwire.SyncStore) {}
func (l *fakeLayer) AudioSocket(http.ResponseWriter, *http.Request)                          {}
func (l *fakeLayer) Capture() Capture                                                        { return l.cap }
func (l *fakeLayer) Hook(recordingwire.Core, recordingwire.WritersInCore, recordingwire.OtherDayRecaps) recordingwire.Hooks {
	return recordingwire.Hooks{}
}
func (l *fakeLayer) AttendResume(recordingwire.Provider)                {}
func (l *fakeLayer) FinalPasses(context.Context)                        {}
func (l *fakeLayer) RoomsSweep(context.Context, recordingwire.Provider) {}
func (l *fakeLayer) HubSweep(recordingwire.RecordingLookup)             {}
func (l *fakeLayer) Wait(context.Context) error                         { return nil }
func (l *fakeLayer) TranscriptionChanged()                              {}
func (l *fakeLayer) TranscriptionJobsCheck(context.Context)             {}
func (l *fakeLayer) JustMeNow(string, string) bool                      { return false }
func (l *fakeLayer) JustMeSent(string, string)                          {}
func (l *fakeLayer) JustMeStarted(string, string, bool, bool)           {}
func (l *fakeLayer) JustMeEnded(string, string, bool)                   {}
func (l *fakeLayer) MeetingTurnSent(string, string, string, bool) (time.Time, error) {
	return time.Time{}, nil
}
func (l *fakeLayer) MeetingTurnNow(string, string) bool                          { return false }
func (l *fakeLayer) MeetingTurnStarted(string, string, bool) bool                { return false }
func (l *fakeLayer) MeetingTurnEnded(string, string) bool                        { return false }
func (l *fakeLayer) MeetingTurnStopped(string, string, proto.Session, bool) bool { return false }
func (l *fakeLayer) MeetingTurnPrompt(string, string, map[string]any)            {}
func (l *fakeLayer) MeetingTurnRunning(context.Context, string, string) (bool, error) {
	return false, nil
}
func (l *fakeLayer) MeetingTurnAgentRunning(context.Context, string) (bool, error) { return false, nil }
func (l *fakeLayer) MeetingTurnUserSpoke(string, string)                           {}
func (l *fakeLayer) MeetingRefuses(context.Context, string, string, string, bool) (proto.ToolResult, bool) {
	return proto.ToolResult{}, false
}
func (l *fakeLayer) RoomRefusesSend(context.Context, string, string, string) error { return nil }
func (l *fakeLayer) RoomToolCall(context.Context, string, string, json.RawMessage) proto.ToolResult {
	return proto.ToolResult{}
}
func (l *fakeLayer) RoomTools() []proto.Tool { return nil }
func (l *fakeLayer) RoomToolNames() []string { return nil }

func TestCaptureOfTeesLinesInterimsAndStateInSeqOrder(t *testing.T) {
	raw := newFakeCapture()
	layer := &fakeLayer{cap: raw}
	cap1 := CaptureOf(layer)
	cap2 := CaptureOf(layer)
	if cap1 == nil || cap2 == nil {
		t.Fatal("CaptureOf returned nil")
	}
	hub := LiveHubOf(cap1)
	if hub == nil || hub != LiveHubOf(cap2) {
		t.Fatal("CaptureOf did not share a stable LiveHub per Layer")
	}

	var mu sync.Mutex
	var got []recordingwire.MeetingLiveEvent
	unreg := hub.AddEventSink(func(ev recordingwire.MeetingLiveEvent) {
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
	})
	defer unreg()

	ctx := context.Background()
	started := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	if _, err := cap1.Put(ctx, "rec-1", recordingwire.RecordingUpload{
		Title:      "Weekly Sync",
		StartedAt:  started,
		Device:     recordingwire.DeviceLark,
		Attendance: recordingwire.AttendanceParticipant,
		Capture:    &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
	}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	var cbLines []CaptureLine
	var cbInterims []string
	feed, err := cap1.OpenFeed(ctx, "rec-1", CaptureCallbacks{
		OnLine:    func(l CaptureLine) { cbLines = append(cbLines, l) },
		OnInterim: func(_ float64, text string) { cbInterims = append(cbInterims, text) },
	})
	if err != nil {
		t.Fatalf("OpenFeed: %v", err)
	}
	if err := feed.Start(nil); err != nil {
		t.Fatalf("Start: %v", err)
	}
	feed.SetCanSpeak(true)

	// Drive interim + final line through CaptureCallbacks.
	raw.lastFeed.cb.OnInterim(1.0, "working on")
	raw.lastFeed.cb.OnLine(CaptureLine{
		N:       1,
		Start:   1.0,
		End:     2.5,
		Text:    "working on the release",
		Speaker: &recordingwire.Speaker{Label: "Speaker A", Owner: true},
	})

	// Drive device-mode captions through AppendLive, plus a duplicate retry that must not double-emit.
	if _, err := cap1.AppendLive(ctx, "rec-1", 0, []recordingwire.LiveSegment{
		{Start: 3.0, End: 4.0, Text: "sounds good", Speaker: &recordingwire.Speaker{Label: "Speaker B", Owner: false}},
		{Start: 4.5, End: 5.5, Text: "let us ship it"},
	}); err != nil {
		t.Fatalf("AppendLive: %v", err)
	}
	if _, err := cap1.AppendLive(ctx, "rec-1", 0, []recordingwire.LiveSegment{
		{Start: 3.0, End: 4.0, Text: "sounds good"},
		{Start: 4.5, End: 5.5, Text: "let us ship it"},
	}); err != nil {
		t.Fatalf("AppendLive retry: %v", err)
	}

	if err := feed.End(6.0); err != nil {
		t.Fatalf("End: %v", err)
	}

	if len(cbLines) != 1 || len(cbInterims) != 1 {
		t.Fatalf("caller callbacks not preserved: lines=%d interims=%d", len(cbLines), len(cbInterims))
	}

	mu.Lock()
	events := slices.Clone(got)
	mu.Unlock()

	wantKinds := []recordingwire.MeetingLiveKind{
		recordingwire.MeetingLiveState,   // Put started
		recordingwire.MeetingLiveState,   // SetCanSpeak(true)
		recordingwire.MeetingLiveInterim, // OnInterim
		recordingwire.MeetingLiveLine,    // OnLine
		recordingwire.MeetingLiveLine,    // AppendLive[0]
		recordingwire.MeetingLiveLine,    // AppendLive[1]
		recordingwire.MeetingLiveState,   // End
	}
	if len(events) != len(wantKinds) {
		t.Fatalf("got %d events, want %d: %+v", len(events), len(wantKinds), events)
	}
	var lastSeq int64
	for i, ev := range events {
		if ev.Kind != wantKinds[i] {
			t.Errorf("event[%d].Kind = %q, want %q", i, ev.Kind, wantKinds[i])
		}
		if ev.RecordingID != "rec-1" || ev.Provider != "lark" {
			t.Errorf("event[%d] identity = (%q, %q), want (rec-1, lark)", i, ev.RecordingID, ev.Provider)
		}
		if ev.Seq <= lastSeq {
			t.Errorf("event[%d].Seq = %d is not strictly greater than %d", i, ev.Seq, lastSeq)
		}
		lastSeq = ev.Seq
	}
	if events[0].State == nil || events[0].State.Phase != recordingwire.MeetingLivePhaseStarted {
		t.Fatalf("event[0].State = %+v, want phase started", events[0].State)
	}
	if events[1].State == nil || !events[1].State.CanSpeak {
		t.Fatalf("event[1].State = %+v, want can_speak true", events[1].State)
	}
	if events[2].Text != "working on" || events[2].Start == nil || *events[2].Start != 1.0 || events[2].End != nil {
		t.Fatalf("interim event = %+v", events[2])
	}
	if events[3].Speaker == nil || !events[3].Speaker.Owner || events[3].Speaker.Label != "Speaker A" {
		t.Fatalf("line[0] speaker = %+v, want owner=true Speaker A", events[3].Speaker)
	}
	if events[4].Speaker == nil || events[4].Speaker.Owner || events[4].Speaker.Label != "Speaker B" {
		t.Fatalf("line[1] speaker = %+v, want owner=false Speaker B", events[4].Speaker)
	}
	if events[5].Speaker != nil {
		t.Fatalf("line[2] speaker = %+v, want nil", events[5].Speaker)
	}
	if events[6].State == nil || events[6].State.Phase != recordingwire.MeetingLivePhaseEnded || events[6].State.CanSpeak {
		t.Fatalf("end event state = %+v, want ended and can_speak=false", events[6].State)
	}
}

func TestCaptureOfPreservesOptionalInterfaces(t *testing.T) {
	plain := WrapCapture(newFakeCapture(), NewLiveHub())
	if _, ok := plain.(captureOwnerMarker); ok {
		t.Fatal("wrapped plain capture unexpectedly satisfied MarkCaptureOwnerAsked")
	}
	if _, ok := plain.(captureCaptionAsker); ok {
		t.Fatal("wrapped plain capture unexpectedly satisfied AskFromCaptions")
	}

	optRaw := &fakeCaptureWithOptionals{fakeCapture: newFakeCapture()}
	wrapped := WrapCapture(optRaw, NewLiveHub())
	marker, ok := wrapped.(captureOwnerMarker)
	if !ok {
		t.Fatal("wrapped capture dropped MarkCaptureOwnerAsked")
	}
	if err := marker.MarkCaptureOwnerAsked(context.Background(), "rec-opt", time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	asker, ok := wrapped.(captureCaptionAsker)
	if !ok {
		t.Fatal("wrapped capture dropped AskFromCaptions")
	}
	if _, err := asker.AskFromCaptions(context.Background(), "rec-opt", "ask-1", 12.0); err != nil {
		t.Fatal(err)
	}
	if optRaw.markedID != "rec-opt" || optRaw.askedID != "rec-opt:ask-1" {
		t.Fatalf("optional methods not forwarded: marked=%q asked=%q", optRaw.markedID, optRaw.askedID)
	}
}

func TestLiveContextRestartRecoveryOwnerFlagAndSeqContinuation(t *testing.T) {
	raw := newFakeCapture()
	started := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
	ctx := context.Background()

	// Pre-restart: record lines (one verified owner from provider, one non-owner carrying an owner-like label).
	capBefore := WrapCapture(raw, NewLiveHub())
	if _, err := capBefore.Put(ctx, "rec-restart", recordingwire.RecordingUpload{
		Title:      "Architecture Review",
		StartedAt:  started,
		Device:     recordingwire.DeviceLark,
		Attendance: recordingwire.AttendanceParticipant,
		Capture:    &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := capBefore.AppendLive(ctx, "rec-restart", 0, []recordingwire.LiveSegment{
		{Start: 1, End: 2, Text: "line one", Speaker: &recordingwire.Speaker{Label: "Alice", Owner: false}},
		{Start: 3, End: 4, Text: "line two", Speaker: &recordingwire.Speaker{Label: "Participant 2", Owner: true}},
		{Start: 5, End: 6, Text: "line three"},
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate hub restart: brand-new LiveHub with empty in-memory buffer over the same persisted Capture.
	hubAfter := NewLiveHub()
	capAfter := WrapCapture(raw, hubAfter)

	list, err := hubAfter.LiveMeetings(ctx, capAfter)
	if err != nil {
		t.Fatalf("LiveMeetings after restart: %v", err)
	}
	if len(list.Meetings) != 1 || list.Meetings[0].ID != "rec-restart" || list.Meetings[0].Provider != "lark" || list.Meetings[0].Title != "Architecture Review" {
		t.Fatalf("LiveMeetings after restart = %+v", list)
	}

	snapCtx, ok, err := hubAfter.LiveMeetingContext(ctx, capAfter, "rec-restart", 0, 10)
	if err != nil || !ok {
		t.Fatalf("LiveMeetingContext after restart: ok=%v err=%v", ok, err)
	}
	if snapCtx.LatestSeq != 3 || len(snapCtx.Lines) != 3 {
		t.Fatalf("context lines after restart: latest=%d len=%d", snapCtx.LatestSeq, len(snapCtx.Lines))
	}
	// Owner flag comes strictly from the provider, never guessed from label.
	if snapCtx.Lines[0].Speaker == nil || snapCtx.Lines[0].Speaker.Owner {
		t.Fatalf("line 0 must keep provider owner=false even with label Alice: %+v", snapCtx.Lines[0].Speaker)
	}
	if snapCtx.Lines[1].Speaker == nil || !snapCtx.Lines[1].Speaker.Owner {
		t.Fatalf("line 1 must preserve provider owner=true: %+v", snapCtx.Lines[1].Speaker)
	}

	// Cursor pagination with since=1&max=1 returns seq 2 only.
	paged, ok, err := hubAfter.LiveMeetingContext(ctx, capAfter, "rec-restart", 1, 1)
	if err != nil || !ok || len(paged.Lines) != 1 || paged.Lines[0].Seq != 2 {
		t.Fatalf("paged context = %+v (ok=%v err=%v)", paged, ok, err)
	}

	// Appending a new line after restart must continue seq strictly above persisted lines (seq >= 4).
	var postRestart []recordingwire.MeetingLiveEvent
	hubAfter.AddEventSink(func(ev recordingwire.MeetingLiveEvent) { postRestart = append(postRestart, ev) })
	if _, err := capAfter.AppendLive(ctx, "rec-restart", 3, []recordingwire.LiveSegment{
		{Start: 7, End: 8, Text: "line four"},
	}); err != nil {
		t.Fatal(err)
	}
	if len(postRestart) != 1 || postRestart[0].Seq != 4 {
		t.Fatalf("post-restart event = %+v, want single event with seq 4", postRestart)
	}

	// Segments-only fallback (no LiveSegments persisted): Speaker.Owner is always false.
	rawSegOnly := newFakeCapture()
	if _, err := rawSegOnly.Put(ctx, "rec-segonly", recordingwire.RecordingUpload{
		Title:     "Segments Fallback",
		StartedAt: started,
		Device:    recordingwire.DeviceLark,
		Capture:   &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
		Segments:  []kbwire.RecordingSegment{{Start: 0, End: 2, Speaker: "Alice", Text: "hello from segments"}},
	}); err != nil {
		t.Fatal(err)
	}
	segHub := NewLiveHub()
	segCtx, ok, err := segHub.LiveMeetingContext(ctx, WrapCapture(rawSegOnly, segHub), "rec-segonly", 0, 10)
	if err != nil || !ok || len(segCtx.Lines) != 1 {
		t.Fatalf("segments fallback = %+v (ok=%v err=%v)", segCtx, ok, err)
	}
	if segCtx.Lines[0].Speaker == nil || segCtx.Lines[0].Speaker.Label != "Alice" || segCtx.Lines[0].Speaker.Owner {
		t.Fatalf("segments fallback must never infer owner=true: %+v", segCtx.Lines[0].Speaker)
	}
}

func TestLiveHubRelayRegistrarAndBotNames(t *testing.T) {
	raw := newFakeCapture()
	hub := NewLiveHub()
	cap := WrapCapture(raw, hub)
	ctx := context.Background()

	if _, err := cap.Put(ctx, "rec-r1", recordingwire.RecordingUpload{
		Title:     "Standup",
		StartedAt: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC),
		Device:    recordingwire.DeviceLark,
		Capture:   &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
	}); err != nil {
		t.Fatal(err)
	}

	reg, ok := cap.(recordingwire.CaptureRelayRegistrar)
	if !ok {
		t.Fatal("wrapped capture does not implement CaptureRelayRegistrar")
	}
	reg.SetBotDisplayNames("rec-r1", []string{" Persona Bot ", "persona bot", "Assistant\nName"})
	if got := hub.BotDisplayNames("rec-r1"); !slices.Equal(got, []string{"Persona Bot", "Assistant Name"}) {
		t.Fatalf("BotDisplayNames = %v", got)
	}

	// No handler yet -> session_not_found.
	res, err := hub.Relay(ctx, cap, "rec-r1", recordingwire.RelayModeSpeak, "hello", "mt_1")
	if err != nil || res.Delivery != recordingwire.RelayDeliveryFailed || res.Reason != recordingwire.RelayReasonSessionNotFound {
		t.Fatalf("unhandled relay = %+v, err=%v", res, err)
	}

	var seen recordingwire.CaptureRelayRequest
	reg.RegisterRelayHandler(recordingwire.CaptureKindLark, func(_ context.Context, req recordingwire.CaptureRelayRequest) (recordingwire.CaptureRelayResult, bool, error) {
		seen = req
		return recordingwire.CaptureRelayResult{
			RelayID:  req.RelayID,
			Delivery: recordingwire.RelayDeliverySpoken,
		}, true, nil
	})
	res, err = hub.Relay(ctx, cap, "rec-r1", recordingwire.RelayModeSpeak, "I will join shortly", "mt_req1")
	if err != nil || res.Delivery != recordingwire.RelayDeliverySpoken {
		t.Fatalf("handled relay = %+v, err=%v", res, err)
	}
	if seen.RecordingID != "rec-r1" || seen.Delivery != recordingwire.RelayModeSpeak || seen.RequestID != "mt_req1" || seen.Text != "I will join shortly" {
		t.Fatalf("unexpected relay request passed to provider: %+v", seen)
	}

	// Invalid inputs are refused before calling any handler.
	if _, err := hub.Relay(ctx, cap, "rec-r1", "invalid", "hi", "mt_2"); !errors.Is(err, ErrInvalidRelayDelivery) {
		t.Fatalf("invalid delivery err = %v", err)
	}
	if _, err := hub.Relay(ctx, cap, "rec-r1", recordingwire.RelayModePost, "   ", "mt_2"); !errors.Is(err, ErrEmptyRelayText) {
		t.Fatalf("empty text err = %v", err)
	}
	if _, err := hub.Relay(ctx, cap, "rec-r1", recordingwire.RelayModePost, strings.Repeat("a", MaxRelayTextRunes+1), "mt_2"); !errors.Is(err, ErrRelayTextTooLong) {
		t.Fatalf("oversize text err = %v", err)
	}
}
