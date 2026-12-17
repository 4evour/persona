package recordinghost

// Live meeting seq stability across restarts, persisted catch-up, session release, and attendance-off interim tests.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/recordingwire"
)

// R1: a meeting.live line keeps the same seq before and after a hub restart, and a consumer that caught up to
// cursor S before the restart can still read every line appended after S through context?since=S.
//
// The production order is followed: the hub's line is persisted to live.json first (LiveAppendHub), then the
// capture feed's "line" frame carries n = its live.json position (modules/recording meeting_transcribe.go).
func TestR34461SeqStableAcrossRestartAndSinceCatchUp(t *testing.T) {
	ctx := context.Background()
	raw := newFakeCapture()
	const id = "rec-seq"
	started := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)

	hub1 := NewLiveHub()
	cap1 := WrapCapture(raw, hub1)
	var events []recordingwire.MeetingLiveEvent
	hub1.AddEventSink(func(ev recordingwire.MeetingLiveEvent) { events = append(events, ev) })

	if _, err := cap1.Put(ctx, id, recordingwire.RecordingUpload{
		Title: "Seq Review", StartedAt: started, Device: recordingwire.DeviceLark,
		Attendance: recordingwire.AttendanceParticipant,
		Capture:    &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
	}); err != nil {
		t.Fatal(err)
	}
	feed, err := cap1.OpenFeed(ctx, id, CaptureCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if err := feed.Start(nil); err != nil {
		t.Fatal(err)
	}
	feed.SetCanSpeak(true)
	cb := raw.lastFeed.cb // the wrapped callbacks modules/recording would call
	line := func(pos int, text string) {
		t.Helper()
		if _, err := raw.AppendLive(ctx, id, pos, []recordingwire.LiveSegment{{Start: float64(pos), End: float64(pos) + 1, Text: text}}); err != nil {
			t.Fatal(err)
		}
		cb.OnLine(CaptureLine{N: pos, Start: float64(pos), End: float64(pos) + 1, Text: text})
	}
	cb.OnInterim(0, "draft zero")
	cb.OnInterim(0, "draft zero again")
	line(0, "line zero")
	cb.OnInterim(1, "draft one")
	line(1, "line one")
	line(2, "line two")

	before := map[string]int64{}
	var cursor int64
	for _, ev := range events {
		if ev.Kind == recordingwire.MeetingLiveLine {
			before[ev.Text] = ev.Seq
			cursor = ev.Seq
		}
	}
	ctx1, ok, err := hub1.LiveMeetingContext(ctx, cap1, id, 0, 50)
	if err != nil || !ok {
		t.Fatalf("context before restart: ok=%v err=%v", ok, err)
	}
	for _, l := range ctx1.Lines {
		if before[l.Text] != l.Seq {
			t.Fatalf("before restart the event seq and the context seq already differ for %q: %d vs %d", l.Text, before[l.Text], l.Seq)
		}
	}

	// Hub restart: a fresh LiveHub over the same persisted capture.
	hub2 := NewLiveHub()
	cap2 := WrapCapture(raw, hub2)
	ctx2, ok, err := hub2.LiveMeetingContext(ctx, cap2, id, 0, 50)
	if err != nil || !ok {
		t.Fatalf("context after restart: ok=%v err=%v", ok, err)
	}
	var problems []string
	for _, l := range ctx2.Lines {
		if want := before[l.Text]; want != l.Seq {
			problems = append(problems, fmt.Sprintf("%q seq %d before restart, %d after", l.Text, want, l.Seq))
		}
	}
	if ctx2.LatestSeq < cursor {
		problems = append(problems, fmt.Sprintf("latest_seq went backwards across the restart: %d < cursor %d", ctx2.LatestSeq, cursor))
	}

	// The capture is resumed after the restart and one more line is heard.
	feed2, err := cap2.OpenFeed(ctx, id, CaptureCallbacks{})
	if err != nil {
		t.Fatal(err)
	}
	if err := feed2.Start(nil); err != nil {
		t.Fatal(err)
	}
	cb2 := raw.lastFeed.cb
	if _, err := raw.AppendLive(ctx, id, 3, []recordingwire.LiveSegment{{Start: 3, End: 4, Text: "line three after restart"}}); err != nil {
		t.Fatal(err)
	}
	cb2.OnLine(CaptureLine{N: 3, Start: 3, End: 4, Text: "line three after restart"})

	caught, ok, err := hub2.LiveMeetingContext(ctx, cap2, id, cursor, 50)
	if err != nil || !ok {
		t.Fatalf("catch-up context: ok=%v err=%v", ok, err)
	}
	found := false
	for _, l := range caught.Lines {
		if l.Text == "line three after restart" {
			found = true
		}
	}
	if !found {
		problems = append(problems, fmt.Sprintf("context?since=%d after the restart does not return the new line (got %d lines, latest_seq %d)", cursor, len(caught.Lines), caught.LatestSeq))
	}
	all, _, _ := hub2.LiveMeetingContext(ctx, cap2, id, 0, 50)
	if len(all.Lines) != 4 {
		var texts []string
		for _, l := range all.Lines {
			texts = append(texts, fmt.Sprintf("%d:%s", l.Seq, l.Text))
		}
		problems = append(problems, fmt.Sprintf("context?since=0 after the restart and one new line returns %d lines %v, want all 4 persisted lines", len(all.Lines), texts))
	}
	if len(problems) > 0 {
		t.Fatalf("meeting.live seq is not stable across a restart, so since= catch-up loses lines:\n  %s", joinLines(problems))
	}
}

// R2: a consumer that fell more than the in-memory buffer behind reads a silent gap: the persisted live log holds
// every line, but context?since= starts at the oldest buffered line and nothing in the answer says lines are missing.
func TestR34461SinceOlderThanBufferIsASilentGap(t *testing.T) {
	ctx := context.Background()
	raw := newFakeCapture()
	const id = "rec-gap"
	hub := NewLiveHub()
	c := WrapCapture(raw, hub)
	if _, err := c.Put(ctx, id, recordingwire.RecordingUpload{
		Title: "Long", StartedAt: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC), Device: recordingwire.DeviceLark,
		Capture: &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
	}); err != nil {
		t.Fatal(err)
	}
	const total = 600
	for i := range total {
		if _, err := c.AppendLive(ctx, id, i, []recordingwire.LiveSegment{{Start: float64(i), End: float64(i) + 1, Text: fmt.Sprintf("line %d", i)}}); err != nil {
			t.Fatal(err)
		}
	}
	got, ok, err := hub.LiveMeetingContext(ctx, c, id, 10, 5)
	if err != nil || !ok || len(got.Lines) == 0 {
		t.Fatalf("context: ok=%v err=%v lines=%d", ok, err, len(got.Lines))
	}
	if got.Lines[0].Seq != 11 {
		t.Fatalf("context?since=10 starts at seq %d (%q) although the persisted live log has all %d lines: lines 11..%d are skipped with no gap marker",
			got.Lines[0].Seq, got.Lines[0].Text, total, got.Lines[0].Seq-1)
	}
}

// R3: ended meetings' live state (up to 500 lines each) is never released from the LiveHub.
func TestR34461EndedMeetingsAreReleased(t *testing.T) {
	ctx := context.Background()
	raw := newFakeCapture()
	hub := NewLiveHub()
	c := WrapCapture(raw, hub)
	const meetings = 40
	for m := range meetings {
		id := fmt.Sprintf("rec-mem-%d", m)
		if _, err := c.Put(ctx, id, recordingwire.RecordingUpload{
			Title: id, StartedAt: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC), Device: recordingwire.DeviceLark,
			Capture: &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
		}); err != nil {
			t.Fatal(err)
		}
		for i := range 20 {
			if _, err := c.AppendLive(ctx, id, i, []recordingwire.LiveSegment{{Start: float64(i), End: float64(i) + 1, Text: fmt.Sprintf("line %d of %s", i, id)}}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := c.Stop(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Put(ctx, id, recordingwire.RecordingUpload{Complete: true}); err != nil {
			t.Fatal(err)
		}
	}
	hub.mu.Lock()
	kept, lines := len(hub.sessions), 0
	for _, s := range hub.sessions {
		lines += len(s.lines)
	}
	hub.mu.Unlock()
	if kept != 0 {
		t.Fatalf("after %d meetings ended and completed, the LiveHub still holds %d sessions with %d buffered lines (never released)", meetings, kept, lines)
	}
}

// R4: interim captions are teed to meeting.live while the owner has set attendance off, although modules/recording
// itself only announces interims to the apps while attendance is not off (meeting_transcribe.go interimLocked).
func TestR34461NoInterimsWhileAttendanceOff(t *testing.T) {
	ctx := context.Background()
	raw := newFakeCapture()
	const id = "rec-off"
	hub := NewLiveHub()
	c := WrapCapture(raw, hub)
	var interims []string
	hub.AddEventSink(func(ev recordingwire.MeetingLiveEvent) {
		if ev.Kind == recordingwire.MeetingLiveInterim {
			interims = append(interims, ev.Text)
		}
	})
	if _, err := c.Put(ctx, id, recordingwire.RecordingUpload{
		Title: "Off", StartedAt: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC), Device: recordingwire.DeviceLark,
		Attendance: recordingwire.AttendanceParticipant,
		Capture:    &recordingwire.MeetingCapture{Kind: recordingwire.CaptureKindLark},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.OpenFeed(ctx, id, CaptureCallbacks{}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetAttendance(ctx, id, recordingwire.AttendanceOff); err != nil {
		t.Fatal(err)
	}
	raw.lastFeed.cb.OnInterim(5, "said while attendance is off")
	if len(interims) != 0 {
		t.Fatalf("meeting.live carried %d interim caption(s) while attendance was off: %q", len(interims), interims)
	}
}

func joinLines(s []string) string {
	out := ""
	for i, v := range s {
		if i > 0 {
			out += "\n  "
		}
		out += v
	}
	return out
}
