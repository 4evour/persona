package meetingbot

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/larkmeetingwire"
	"github.com/nwverse/persona/server/internal/meetingwire"
)

// The Feishu provider of the meetings layer: the calendar view and a series' instances as occurrences, the join as the
// owner's pick, what is Feishu's kept behind it.
func TestFeishuProviderCalendarSeriesAndJoin(t *testing.T) {
	feishu := newJoinFeishu(t)
	now := time.Now().UTC().Truncate(time.Second)
	repeating := calendarEvent("uid-9_1765785600", "Weekly", now.Add(26*time.Hour), now.Add(27*time.Hour), "vc", "https://vc.feishu.cn/j/111222333", "cal_owner", "Me", "default")
	declined := calendarEvent("uid-9_1766390400", "Weekly", now.Add(194*time.Hour), now.Add(195*time.Hour), "vc", "https://vc.feishu.cn/j/111222333", "cal_owner", "Me", "default")
	declined["self_rsvp_status"] = "decline"
	feishu.calendar = []map[string]any{
		repeating, declined,
		calendarEvent("one_0", "Offsite", now.Add(30*time.Hour), now.Add(31*time.Hour), "vc", "https://vc.feishu.cn/j/444555666", "cal_alex", "Alex Doe", "private"),
		calendarEvent("zoom_0", "Elsewhere", now.Add(time.Hour), now.Add(2*time.Hour), "third_party", "https://example.com/m/1", "cal_owner", "Me", "default"),
	}
	seriesCode := 0
	prev := feishu.fakeFeishuServer.extra
	feishu.fakeFeishuServer.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/instances") {
			if !strings.Contains(r.URL.Path, "/events/uid-9_0/") {
				t.Errorf("instances asked of %s", r.URL.Path)
			}
			if seriesCode != 0 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code":193003,"msg":"event is deleted"}`))
				return true
			}
		}
		return prev(w, r)
	}
	capPort := newFakeCapturePort(true)
	host := newJoinHost(t, feishu.fakeFeishuServer, capPort, t.Context())
	host.calendarTok = "u-owner"
	svc := joinService(t, host)
	p := svc.MeetingProvider()

	if p.ID() != FeishuProvider {
		t.Fatalf("id = %s", p.ID())
	}
	if owner, on := p.Owner(); !on || owner != "ou_owner" {
		t.Fatalf("Owner = %q, %v", owner, on)
	}
	cal, err := p.Calendar(t.Context(), now, now.Add(14*24*time.Hour))
	if err != nil || cal.Access != meetingwire.MeetingCalendarAccessReady || len(cal.Occurrences) != 3 {
		t.Fatalf("Calendar = %+v, %v; want the three Feishu video meetings", cal, err)
	}
	first := cal.Occurrences[0]
	if first.Series != "uid-9_0" || first.Meeting != "111222333" || first.Display != "111 222 333" || !first.IsOrganizer || first.Declined {
		t.Fatalf("occurrence = %+v", first)
	}
	if !cal.Occurrences[1].Declined || cal.Occurrences[2].Series != "" || !cal.Occurrences[2].Private || cal.Occurrences[2].OrganizerName != "Alex Doe" {
		t.Fatalf("occurrences = %+v", cal.Occurrences)
	}
	occ, err := p.Series(t.Context(), "uid-9_0", now, now.Add(700*24*time.Hour))
	if err != nil || len(occ) == 0 {
		t.Fatalf("Series = %+v, %v", occ, err)
	}
	seriesCode = 193003
	if _, err := p.Series(t.Context(), "uid-9_0", now, now.Add(time.Hour)); !errors.Is(err, meetingwire.ErrSeriesGone) {
		t.Fatalf("a deleted series: %v", err)
	}

	if no, display, ok := p.ParseMeeting("https://vc.feishu.cn/j/123456789"); !ok || no != "123456789" || display != "123 456 789" {
		t.Fatalf("ParseMeeting = %q %q %v", no, display, ok)
	}
	if _, _, ok := p.ParseMeeting("https://example.com/j/123456789"); ok {
		t.Fatal("a link of another host read as a Feishu meeting")
	}
	if p.CheckPasscode(strings.Repeat("9", 65)) == nil {
		t.Fatal("a 65-character password taken")
	}

	// Joined at once: the join id is the recording, and the bot holds it.
	j, err := p.Join(i18n.With(t.Context(), i18n.En), meetingwire.JoinOrder{Meeting: "123456789", Passcode: "2468"})
	if err != nil || j.State != meetingwire.MeetingJoinStateJoined || j.JoinID == "" || j.RecordingID != string(j.JoinID) || j.Provider != FeishuProvider {
		t.Fatalf("Join = %+v, %v", j, err)
	}
	if body := feishu.lastJoin(t); body["password"] != "2468" {
		t.Fatalf("join body = %v", body)
	}
	if !p.Holds(j.JoinID) {
		t.Fatal("the bot in the meeting does not hold its join")
	}
	if st, ok := p.JoinStatus(t.Context(), j.JoinID); !ok || st.State != meetingwire.MeetingJoinStateJoined {
		t.Fatalf("JoinStatus = %+v, %v", st, ok)
	}
}

func TestFeishuProviderBackgroundFailureTellsTheOwner(t *testing.T) {
	feishu := newJoinFeishu(t)
	feishu.joinErrCode, feishu.joinErrMsg = 121009, "password required"
	capPort := newFakeCapturePort(true)
	host := newJoinHost(t, feishu.fakeFeishuServer, capPort, t.Context())
	svc := joinService(t, host)
	p := svc.MeetingProvider()

	j, err := p.Join(t.Context(), meetingwire.JoinOrder{Meeting: "123456789", Title: "Board", Background: true})
	if err != nil || j.State != meetingwire.MeetingJoinStateFailed || j.Action != meetingwire.MeetingJoinActionPasscode ||
		j.Reason != string(larkmeetingwire.LarkMeetingJoinReasonPasswordRequired) || !j.Retryable {
		t.Fatalf("Join = %+v, %v", j, err)
	}
	texts := feishu.ownerTexts()
	if len(texts) != 1 || !strings.Contains(texts[0], "Board") {
		t.Fatalf("owner told %q, want the failure of “Board”", texts)
	}
	// Asked from a page, the owner is not told in the chat as well.
	if _, err := p.Join(t.Context(), meetingwire.JoinOrder{Meeting: "987654321"}); err != nil || len(feishu.ownerTexts()) != 1 {
		t.Fatalf("a join from a page told the owner in the chat: %q", feishu.ownerTexts())
	}
	host.setOff(true)
	if _, on := p.Owner(); on {
		t.Fatal("on with Join online meetings off")
	}
	if _, err := p.Join(t.Context(), meetingwire.JoinOrder{Meeting: "123456789"}); !errors.Is(err, meetingwire.ErrOff) {
		t.Fatalf("Join while off: %v", err)
	}
}
