package meetingbot

// Second-round independent review regression test for #33462 (#33376).

import (
	"strings"
	"testing"
	"time"
)

// RR2-5: UpcomingAll (GET /api/v1/meetings/lark/upcoming?include_all=1) must strip title, location, organizer,
// attendees, and meeting_no from private events on the server so no caller receives private event details.
func TestRR2UpcomingAllDoesNotHandOutPrivateEventDetails(t *testing.T) {
	feishu := newJoinFeishu(t)
	now := time.Now().UTC().Truncate(time.Second)
	private := calendarEvent("ev_private", "SECRETEVENT therapy", now.Add(30*time.Minute), now.Add(90*time.Minute), "no_meeting",
		"", "cal_other", "SECRETORG Example", "private")
	private["location"] = map[string]any{"name": "SECRETROOM clinic"}
	private["attendees"] = []map[string]any{{"type": "user", "display_name": "SECRETPERSON Example"}}
	feishu.calendar = []map[string]any{private}
	host := newJoinHost(t, feishu.fakeFeishuServer, newFakeCapturePort(true), t.Context())
	host.calendarTok = "u-owner"
	svc := joinService(t, host)

	all, err := svc.UpcomingAll(t.Context())
	if err != nil || len(all.Events) != 1 || !all.Events[0].Private {
		t.Fatalf("control: UpcomingAll = %+v, %v; want the one private event", all, err)
	}
	ev := all.Events[0]
	leaked := strings.Join(append([]string{ev.Title, ev.Location, ev.OrganizerName, ev.MeetingNo}, ev.Attendees...), " | ")
	if strings.Contains(leaked, "SECRET") || ev.Title != "" || ev.Location != "" || ev.OrganizerName != "" || ev.MeetingNo != "" || len(ev.Attendees) != 0 || ev.EventID != "" {
		t.Errorf("UpcomingAll hands out a private event's details: %+v", ev)
	}
}
