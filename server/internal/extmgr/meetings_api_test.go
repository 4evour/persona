package extmgr

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/meetingwire"
)

// routeProvider is a meeting provider for the routes: one meeting tomorrow, joins that get in.
type routeProvider struct{ start time.Time }

func (p routeProvider) ID() meetingwire.MeetingProviderID { return "fake" }
func (p routeProvider) Owner() (string, bool)             { return "acct", true }
func (p routeProvider) Calendar(context.Context, time.Time, time.Time) (meetingwire.CalendarRead, error) {
	return meetingwire.CalendarRead{Access: meetingwire.MeetingCalendarAccessReady, Occurrences: []meetingwire.Occurrence{{
		Event: "ev_1", Series: "ev_0", Title: "Weekly", Start: p.start, End: p.start.Add(time.Hour), Meeting: "123456789", Display: "123 456 789"}}}, nil
}
func (p routeProvider) Series(context.Context, meetingwire.MeetingSeriesID, time.Time, time.Time) ([]meetingwire.Occurrence, error) {
	later := p.start.Add(60 * 24 * time.Hour)
	return []meetingwire.Occurrence{{Event: "ev_2", Series: "ev_0", Title: "Weekly", Start: later, End: later.Add(time.Hour),
		Meeting: "123456789", Display: "123 456 789"}}, nil
}
func (p routeProvider) AskCalendarGrant(context.Context) (string, error) {
	return "https://example.com/grant", nil
}
func (p routeProvider) ParseMeeting(input string) (string, string, bool) {
	return "123456789", "123 456 789", input == "123456789"
}
func (p routeProvider) CheckPasscode(string) error { return nil }
func (p routeProvider) Join(context.Context, meetingwire.JoinOrder) (meetingwire.MeetingJoin, error) {
	return meetingwire.MeetingJoin{Provider: "fake", JoinID: "j-1", State: meetingwire.MeetingJoinStateWaiting}, nil
}
func (p routeProvider) JoinStatus(_ context.Context, id meetingwire.MeetingJoinID) (meetingwire.MeetingJoin, bool) {
	return meetingwire.MeetingJoin{Provider: "fake", JoinID: id, State: meetingwire.MeetingJoinStateWaiting}, id == "j-1"
}
func (p routeProvider) StopJoin(context.Context, meetingwire.MeetingJoinID) bool { return true }
func (p routeProvider) Holds(meetingwire.MeetingJoinID) bool                     { return true }
func (p routeProvider) TellOwner(context.Context, string, string) error          { return nil }

func TestMeetingsRoutes(t *testing.T) {
	w := newBotWorld(t)
	w.h.meetingsRoutes(w.mux.(*http.ServeMux))
	w.pair(t)
	svc := installFakeMeetingService(w.h)

	// No provider (the lark module left out, or its bot not a provider): off, and no feature.
	if code, out := w.doAsCaller(t, ownApp, "GET", "/api/v1/meetings/upcoming", ""); code != http.StatusConflict || out["code"] != codeMeetingsOff {
		t.Fatalf("no provider: %d %v", code, out)
	}
	if slices.Contains(w.h.features(), meetingsJoinFeature) {
		t.Fatal("meetings_join without a provider")
	}

	svc.provider = routeProvider{start: time.Now().Add(26 * time.Hour).Truncate(time.Second)}
	if !slices.Contains(w.h.features(), meetingsJoinFeature) {
		t.Fatal("no meetings_join with a provider")
	}
	for _, p := range []principal{{Role: roleFull, ID: "dev_paired", Paired: true}, {Role: roleFull, ID: "dev_ext", Extension: "x"}, {Role: roleAnswer, ID: "w"}} {
		if code, out := w.doAsCaller(t, p, "GET", "/api/v1/meetings/bookings", ""); code != http.StatusForbidden || out["code"] != codeMeetingsForbidden {
			t.Fatalf("%+v: %d %v", p, code, out)
		}
	}
	code, out := w.doAsCaller(t, ownApp, "GET", "/api/v1/meetings/upcoming?days=14", "")
	events, _ := out["events"].([]any)
	if code != http.StatusOK || len(events) != 1 || events[0].(map[string]any)["repeating"] != true {
		t.Fatalf("upcoming: %d %v", code, out)
	}
	if code, out := w.doAsCaller(t, ownApp, "GET", "/api/v1/meetings/upcoming?days=x", ""); code != http.StatusBadRequest || out["code"] != codeMeetingsInvalid {
		t.Fatalf("bad days: %d %v", code, out)
	}
	code, out = w.doAsCaller(t, ownApp, "POST", "/api/v1/meetings/bookings", `{"provider":"fake","event_id":"ev_1","repeat":"series"}`)
	id, _ := out["id"].(string)
	if code != http.StatusOK || id == "" || out["repeat"] != "series" || out["source"] != "owner" || out["provider"] != "fake" {
		t.Fatalf("book: %d %v", code, out)
	}
	if code, out := w.doAsCaller(t, ownApp, "POST", "/api/v1/meetings/bookings", `{"input":"nope","start":"2030-01-01T00:00:00Z"}`); code != http.StatusBadRequest || out["code"] != codeMeetingsInvalid {
		t.Fatalf("bad booking: %d %v", code, out)
	}
	code, out = w.doAsCaller(t, ownApp, "GET", "/api/v1/meetings/bookings", "")
	if list, _ := out["bookings"].([]any); code != http.StatusOK || len(list) != 1 {
		t.Fatalf("bookings: %d %v", code, out)
	}
	code, out = w.doAsCaller(t, ownApp, "POST", "/api/v1/meetings/bookings/"+id+"/skip", ``)
	if next, _ := out["next"].(map[string]any); code != http.StatusOK || out["id"] != id || next["event_id"] != "ev_2" {
		t.Fatalf("skip: %d %v", code, out)
	}
	if code, out := w.doAsCaller(t, ownApp, "POST", "/api/v1/meetings/join", `{"input":"123456789"}`); code != http.StatusOK || out["join_id"] != "j-1" {
		t.Fatalf("join: %d %v", code, out)
	}
	if code, out := w.doAsCaller(t, ownApp, "GET", "/api/v1/meetings/joins/j-1", ""); code != http.StatusOK || out["state"] != "waiting" {
		t.Fatalf("join status: %d %v", code, out)
	}
	if code, out := w.doAsCaller(t, ownApp, "GET", "/api/v1/meetings/joins/zzz", ""); code != http.StatusNotFound || out["code"] != codeMeetingsNotFound {
		t.Fatalf("unknown join: %d %v", code, out)
	}
	code, out = w.doAsCaller(t, ownApp, "DELETE", "/api/v1/meetings/bookings/"+id, "")
	if list, _ := out["bookings"].([]any); code != http.StatusOK || len(list) != 0 {
		t.Fatalf("cancel: %d %v", code, out)
	}
	if code, out := w.doAsCaller(t, ownApp, "DELETE", "/api/v1/meetings/bookings/"+id, ""); code != http.StatusNotFound {
		t.Fatalf("cancel again: %d %v", code, out)
	}
}
