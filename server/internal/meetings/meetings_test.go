package meetings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/meetingwire"
)

// fakeProvider is a meeting provider whose calendar, series and joins the tests set.
type fakeProvider struct {
	mu        sync.Mutex
	id        meetingwire.MeetingProviderID
	owner     string
	on        bool
	calendar  []meetingwire.Occurrence // what the calendar view gives
	series    []meetingwire.Occurrence // what a series' own occurrences add (beyond the view)
	seriesErr error
	seriesAsk int
	state     meetingwire.MeetingJoinState // what a join answers (joined when empty)
	joins     []meetingwire.JoinOrder
	status    map[meetingwire.MeetingJoinID]meetingwire.MeetingJoin
	holds     map[meetingwire.MeetingJoinID]bool
	stopped   []meetingwire.MeetingJoinID
	told      []string
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{id: "fake", owner: "acct-1", on: true, status: map[meetingwire.MeetingJoinID]meetingwire.MeetingJoin{},
		holds: map[meetingwire.MeetingJoinID]bool{}}
}

var _ meetingwire.Provider = (*fakeProvider)(nil)

func (p *fakeProvider) ID() meetingwire.MeetingProviderID { return p.id }
func (p *fakeProvider) Owner() (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.owner, p.on
}

func (p *fakeProvider) Calendar(_ context.Context, from, to time.Time) (meetingwire.CalendarRead, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := meetingwire.CalendarRead{Access: meetingwire.MeetingCalendarAccessReady}
	for _, o := range p.calendar {
		if o.End.After(from) && o.Start.Before(to) {
			out.Occurrences = append(out.Occurrences, o)
		}
	}
	return out, nil
}

func (p *fakeProvider) Series(_ context.Context, series meetingwire.MeetingSeriesID, from, to time.Time) ([]meetingwire.Occurrence, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seriesAsk++
	if p.seriesErr != nil {
		return nil, p.seriesErr
	}
	var out []meetingwire.Occurrence
	for _, o := range append(slices.Clone(p.calendar), p.series...) {
		if o.Series == series && o.End.After(from) && o.Start.Before(to) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (p *fakeProvider) AskCalendarGrant(context.Context) (string, error) {
	return "https://example.com/grant", nil
}

func (p *fakeProvider) ParseMeeting(input string) (string, string, bool) {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		if r == ' ' || r == '-' {
			return -1
		}
		return 'x'
	}, input)
	if len(digits) != 9 || strings.Contains(digits, "x") {
		return "", "", false
	}
	return digits, digits[:3] + " " + digits[3:6] + " " + digits[6:], true
}

func (p *fakeProvider) CheckPasscode(passcode string) error {
	if len(passcode) > 64 {
		return meetingwire.ErrBadInput
	}
	return nil
}

func (p *fakeProvider) Join(_ context.Context, order meetingwire.JoinOrder) (meetingwire.MeetingJoin, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.joins = append(p.joins, order)
	id := meetingwire.MeetingJoinID(fmt.Sprintf("join-%d", len(p.joins)))
	state := p.state
	if state == "" {
		state = meetingwire.MeetingJoinStateJoined
	}
	j := meetingwire.MeetingJoin{Provider: p.id, JoinID: id, State: state}
	p.status[id] = j
	p.holds[id] = state == meetingwire.MeetingJoinStateJoined || state == meetingwire.MeetingJoinStateWaiting
	return j, nil
}

func (p *fakeProvider) JoinStatus(_ context.Context, id meetingwire.MeetingJoinID) (meetingwire.MeetingJoin, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	j, ok := p.status[id]
	return j, ok
}

func (p *fakeProvider) StopJoin(_ context.Context, id meetingwire.MeetingJoinID) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = append(p.stopped, id)
	if j, ok := p.status[id]; ok && j.State == meetingwire.MeetingJoinStateWaiting {
		j.State = meetingwire.MeetingJoinStateCancelled
		p.status[id] = j
		p.holds[id] = false
		return true
	}
	return false
}

func (p *fakeProvider) Holds(id meetingwire.MeetingJoinID) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.holds[id]
}

func (p *fakeProvider) TellOwner(_ context.Context, text, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.told = append(p.told, text)
	return nil
}

func (p *fakeProvider) set(fn func(p *fakeProvider)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(p)
}

func (p *fakeProvider) joined() []meetingwire.JoinOrder {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.joins)
}

func (p *fakeProvider) notices() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.told)
}

// fakeHost keeps settings in memory and seals with a visible prefix.
type fakeHost struct {
	mu        sync.Mutex
	providers []meetingwire.Provider
	settings  map[string][]byte
	logs      []string
}

func (h *fakeHost) Providers() []meetingwire.Provider {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.providers)
}

func (h *fakeHost) Setting(_ context.Context, key string, out any) (bool, error) {
	h.mu.Lock()
	raw, ok := h.settings[key]
	h.mu.Unlock()
	if !ok {
		return false, nil
	}
	return true, json.Unmarshal(raw, out)
}

func (h *fakeHost) PutSetting(_ context.Context, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.settings[key] = raw
	h.mu.Unlock()
	return nil
}

func (h *fakeHost) SealSecret(plain string) (string, error) { return "sealed:" + plain, nil }
func (h *fakeHost) OpenSecret(sealed string) (string, error) {
	if !strings.HasPrefix(sealed, "sealed:") {
		return "", errors.New("cannot open")
	}
	return strings.TrimPrefix(sealed, "sealed:"), nil
}
func (h *fakeHost) UserLang() i18n.Lang { return i18n.En }
func (h *fakeHost) Logf(format string, args ...any) {
	h.mu.Lock()
	h.logs = append(h.logs, fmt.Sprintf(format, args...))
	h.mu.Unlock()
}

func (h *fakeHost) stored() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return string(h.settings[bookingsKey])
}

func (h *fakeHost) logText() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.logs, "\n")
}

// testClock is the service's clock, moved by the tests.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

// base is a Tuesday morning; meetings are set from it.
var base = time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)

func occ(id, series, title string, start time.Time, length time.Duration, meeting string) meetingwire.Occurrence {
	return meetingwire.Occurrence{Event: meetingwire.MeetingEventID(id), Series: meetingwire.MeetingSeriesID(series), Title: title,
		Start: start, End: start.Add(length), Meeting: meeting, Display: meeting}
}

type rig struct {
	host  *fakeHost
	p     *fakeProvider
	clock *testClock
	svc   *Service
}

func newRig(t *testing.T) *rig {
	t.Helper()
	p := newFakeProvider()
	host := &fakeHost{providers: []meetingwire.Provider{p}, settings: map[string][]byte{}}
	r := &rig{host: host, p: p, clock: &testClock{now: base}}
	r.svc = r.restart()
	return r
}

// restart is a new service over the same host and clock, as after a restart of the manager.
func (r *rig) restart() *Service {
	svc := New(r.host)
	svc.noLoop = true
	svc.SetClock(r.clock.Now)
	svc.Start(context.Background())
	return svc
}

func (r *rig) at(t time.Time) time.Time {
	r.clock.set(t)
	return r.svc.Sweep(context.Background())
}

func (r *rig) bookings(t *testing.T) []meetingwire.MeetingBooking {
	t.Helper()
	out, err := r.svc.Bookings(context.Background())
	if err != nil {
		t.Fatalf("Bookings: %v", err)
	}
	return out.Bookings
}

func (r *rig) book(t *testing.T, req meetingwire.MeetingBookingRequest) meetingwire.MeetingBooking {
	t.Helper()
	b, err := r.svc.Book(context.Background(), OwnerBooking(req))
	if err != nil {
		t.Fatalf("Book(%+v): %v", req, err)
	}
	return b
}

func TestBookAFutureMeetingJoinsShortlyBeforeItStarts(t *testing.T) {
	r := newRig(t)
	start := base.Add(26 * time.Hour) // tomorrow, beyond today's 12 hours
	r.p.set(func(p *fakeProvider) {
		p.calendar = []meetingwire.Occurrence{occ("ev-1_0", "", "Budget review", start, time.Hour, "123456789")}
	})

	up, err := r.svc.Upcoming(context.Background(), time.Time{}, 14)
	if err != nil || len(up.Events) != 1 || up.Events[0].EventID != "ev-1_0" || up.Events[0].Repeating {
		t.Fatalf("Upcoming = %+v, %v; want tomorrow's meeting", up, err)
	}
	if !up.Until.Equal(base.Add(14 * 24 * time.Hour)) {
		t.Fatalf("until = %v", up.Until)
	}

	b := r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "ev-1_0", Passcode: "2468"})
	if b.Repeat != meetingwire.MeetingBookingRepeatOnce || b.Source != meetingwire.MeetingBookingSourceOwner || b.Next == nil ||
		!b.Next.Start.Equal(start) || b.Next.JoinID != "" || b.Title != "Budget review" {
		t.Fatalf("booking = %+v", b)
	}
	if stored := r.host.stored(); !strings.Contains(stored, "sealed:2468") || strings.Contains(stored, `"2468"`) {
		t.Fatalf("the passcode is not kept sealed: %s", stored)
	}
	if up, _ := r.svc.Upcoming(context.Background(), time.Time{}, 14); up.Events[0].BookingID != b.ID {
		t.Fatalf("the listed meeting is not marked booked: %+v", up.Events[0])
	}

	// Nothing happens until shortly before it starts.
	wake := r.at(base.Add(time.Hour))
	if n := len(r.p.joined()); n != 0 {
		t.Fatalf("joined %d times a day ahead", n)
	}
	if want := start.Add(-defaultLead); !wake.Equal(want) && wake.After(want) {
		t.Fatalf("next run %v, want by %v", wake, want)
	}
	r.at(start.Add(-4 * time.Minute))
	joins := r.p.joined()
	if len(joins) != 1 || joins[0].Meeting != "123456789" || joins[0].Passcode != "2468" || !joins[0].Background ||
		!joins[0].GiveUp.Equal(start.Add(time.Hour)) || joins[0].Event != "ev-1_0" {
		t.Fatalf("joins = %+v", joins)
	}
	if list := r.bookings(t); len(list) != 1 || list[0].Next == nil || list[0].Next.JoinID != "join-1" {
		t.Fatalf("the booking does not show its join: %+v", list)
	}
	r.at(start.Add(-3 * time.Minute))
	if n := len(r.p.joined()); n != 1 {
		t.Fatalf("handed over %d times", n)
	}
	// Once the meeting is over, the booking is gone.
	r.at(start.Add(61 * time.Minute))
	if list := r.bookings(t); len(list) != 0 {
		t.Fatalf("bookings after the meeting = %+v", list)
	}
	if logs := r.host.logText(); strings.Contains(logs, "Budget review") || strings.Contains(logs, "123456789") || strings.Contains(logs, "2468") {
		t.Fatalf("the logs carry a title, a meeting number or a passcode:\n%s", logs)
	}
}

func TestBookingsSurviveARestart(t *testing.T) {
	r := newRig(t)
	start := base.Add(3 * 24 * time.Hour)
	r.p.set(func(p *fakeProvider) {
		p.calendar = []meetingwire.Occurrence{
			occ("w_1", "w_0", "Weekly", start, time.Hour, "111111111"),
			occ("w_2", "w_0", "Weekly", start.Add(7*24*time.Hour), time.Hour, "111111111"),
		}
	})
	b := r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "w_1", Repeat: meetingwire.MeetingBookingRepeatSeries})

	r.svc = r.restart()
	if list := r.bookings(t); len(list) != 1 || list[0].ID != b.ID || list[0].Repeat != meetingwire.MeetingBookingRepeatSeries {
		t.Fatalf("bookings after a restart = %+v", list)
	}
	r.at(start.Add(-2 * time.Minute))
	if n := len(r.p.joined()); n != 1 {
		t.Fatalf("joins = %d, want 1", n)
	}
	// Handed over before another restart: not handed over twice.
	r.svc = r.restart()
	r.at(start.Add(-time.Minute))
	if joins := r.p.joined(); len(joins) != 1 {
		t.Fatalf("handed over again after a restart: %+v", joins)
	}
	if list := r.bookings(t); len(list) != 1 || list[0].Next == nil || list[0].Next.JoinID != "join-1" {
		t.Fatalf("the series does not hold its join across a restart: %+v", list)
	}
}

func TestSeriesFollowsMovedCancelledAndRenumberedOccurrences(t *testing.T) {
	r := newRig(t)
	day := 24 * time.Hour
	d1 := base.Add(day + 2*time.Hour)
	moved := d1.Add(day + 2*time.Hour) // the second occurrence, moved two hours later (same id)
	d4 := d1.Add(3 * day)              // the third (d1+2 days) is cancelled
	r.p.set(func(p *fakeProvider) {
		p.calendar = []meetingwire.Occurrence{
			occ("s_1", "s_0", "Standup", d1, 30*time.Minute, "222222222"),
			occ("s_2", "s_0", "Standup", d1.Add(day), 30*time.Minute, "222222222"),
			occ("s_3", "s_0", "Standup", d1.Add(2*day), 30*time.Minute, "222222222"),
			occ("s_4", "s_0", "Standup", d4, 30*time.Minute, "222222222"),
		}
	})
	b := r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "s_1", Repeat: meetingwire.MeetingBookingRepeatSeries})
	if b.Next == nil || b.Next.EventID != "s_1" {
		t.Fatalf("booking = %+v", b)
	}
	// After booking: the second occurrence moves, the third is cancelled, the fourth gets another meeting number.
	r.p.set(func(p *fakeProvider) {
		p.calendar[1].Start, p.calendar[1].End = moved, moved.Add(30*time.Minute)
		p.calendar = slices.Delete(p.calendar, 2, 3)
		p.calendar[2].Meeting = "333333333"
	})

	r.at(d1.Add(-4 * time.Minute))
	r.at(d1.Add(40 * time.Minute)) // the first is over
	if list := r.bookings(t); len(list) != 1 || list[0].Next == nil || list[0].Next.EventID != "s_2" || !list[0].Next.Start.Equal(moved) {
		t.Fatalf("next after the first = %+v, want the moved second at %v", list, moved)
	}
	r.at(d1.Add(day - 4*time.Minute)) // the second's old time: nothing
	if n := len(r.p.joined()); n != 1 {
		t.Fatalf("joins at the moved occurrence's old time = %d, want 1", n)
	}
	r.at(moved.Add(-4 * time.Minute))
	r.at(moved.Add(40 * time.Minute))
	r.at(d1.Add(2*day - 4*time.Minute)) // the cancelled one: nothing
	r.at(d4.Add(-4 * time.Minute))
	joins := r.p.joined()
	if len(joins) != 3 {
		t.Fatalf("joins = %+v, want the first, the moved second and the fourth", joins)
	}
	if joins[1].Event != "s_2" || !joins[1].GiveUp.Equal(moved.Add(30*time.Minute)) || joins[2].Event != "s_4" || joins[2].Meeting != "333333333" {
		t.Fatalf("joins = %+v: the moved one at its new time, the fourth with the number the calendar gives now", joins)
	}
	if len(r.p.notices()) != 0 {
		t.Fatalf("the owner was told something: %v", r.p.notices())
	}
}

func TestSeriesEndsWhenNoOccurrenceIsLeftOrItIsGone(t *testing.T) {
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprint("gone=", gone), func(t *testing.T) {
			r := newRig(t)
			start := base.Add(2 * time.Hour)
			r.p.set(func(p *fakeProvider) {
				p.calendar = []meetingwire.Occurrence{occ("e_9", "e_0", "Retro", start, time.Hour, "444444444")}
			})
			r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "e_9", Repeat: meetingwire.MeetingBookingRepeatSeries})
			r.at(start.Add(-time.Minute))
			if n := len(r.p.joined()); n != 1 {
				t.Fatalf("joins = %d", n)
			}
			if gone {
				r.p.set(func(p *fakeProvider) { p.calendar, p.seriesErr = nil, meetingwire.ErrSeriesGone })
			}
			r.at(start.Add(2 * time.Hour))
			if list := r.bookings(t); len(list) != 0 {
				t.Fatalf("the series booking outlived its series: %+v", list)
			}
			notices := r.p.notices()
			want := i18n.T(i18n.En, "hub-meetings.booking_series_ended", i18n.Args{"meeting": "“Retro”"})
			if len(notices) != 1 || notices[0] != want {
				t.Fatalf("notices = %q, want %q", notices, want)
			}
		})
	}
}

func TestSeriesKeepsANextOccurrenceBeyondTheCalendarView(t *testing.T) {
	r := newRig(t)
	far := base.Add(60 * 24 * time.Hour)
	r.p.set(func(p *fakeProvider) {
		p.calendar = []meetingwire.Occurrence{occ("q_1", "q_0", "Quarterly", base.Add(time.Hour), time.Hour, "555555555")}
		p.series = []meetingwire.Occurrence{occ("q_2", "q_0", "Quarterly", far, time.Hour, "555555555")}
	})
	r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "q_1", Repeat: meetingwire.MeetingBookingRepeatSeries})
	r.at(base.Add(57 * time.Minute))
	r.at(base.Add(3 * time.Hour))
	list := r.bookings(t)
	if len(list) != 1 || list[0].Next == nil || !list[0].Next.Start.Equal(far) {
		t.Fatalf("bookings = %+v, want the next occurrence two months ahead", list)
	}
	asked := r.p.seriesAsk
	r.at(base.Add(3*time.Hour + 20*time.Minute))
	if r.p.seriesAsk != asked {
		t.Fatalf("the series was asked again %d times within %v", r.p.seriesAsk-asked, seriesCheckEvery)
	}
	if list := r.bookings(t); list[0].Next == nil || !list[0].Next.Start.Equal(far) {
		t.Fatalf("the next occurrence beyond the view was dropped: %+v", list)
	}
}

func TestADeclinedOccurrenceIsPassed(t *testing.T) {
	r := newRig(t)
	d1 := base.Add(26 * time.Hour)
	r.p.set(func(p *fakeProvider) {
		p.calendar = []meetingwire.Occurrence{
			occ("d_1", "d_0", "1:1", d1, time.Hour, "666666666"),
			occ("d_2", "d_0", "1:1", d1.Add(7*24*time.Hour), time.Hour, "666666666"),
		}
	})
	r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "d_1", Repeat: meetingwire.MeetingBookingRepeatSeries})
	r.p.set(func(p *fakeProvider) { p.calendar[0].Declined = true })
	r.at(d1.Add(-4 * time.Minute))
	if n := len(r.p.joined()); n != 0 {
		t.Fatalf("joined an occurrence the owner declined")
	}
	if list := r.bookings(t); len(list) != 1 || list[0].Next == nil || list[0].Next.EventID != "d_2" {
		t.Fatalf("bookings = %+v, want the next occurrence", list)
	}
}

func TestACancelledOnceMeetingEndsItsBookingAndTellsTheOwner(t *testing.T) {
	r := newRig(t)
	start := base.Add(30 * time.Hour)
	r.p.set(func(p *fakeProvider) {
		p.calendar = []meetingwire.Occurrence{occ("c_0", "", "Offsite", start, time.Hour, "777777777")}
	})
	r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "c_0"})
	r.p.set(func(p *fakeProvider) { p.calendar = nil })
	r.at(base.Add(refresh))
	if list := r.bookings(t); len(list) != 0 {
		t.Fatalf("bookings = %+v", list)
	}
	want := i18n.T(i18n.En, "hub-meetings.booking_event_gone", i18n.Args{"meeting": "“Offsite”"})
	if n := r.p.notices(); len(n) != 1 || n[0] != want {
		t.Fatalf("notices = %q", n)
	}
	if n := len(r.p.joined()); n != 0 {
		t.Fatalf("joined a cancelled meeting")
	}
}

func TestOverlappingBookingsTheOneThatStartsFirstWins(t *testing.T) {
	r := newRig(t)
	a := base.Add(2 * time.Hour)   // 10:00 – 11:00, booked second
	b := a.Add(30 * time.Minute)   // 10:30 – 11:30, booked first
	tie := base.Add(6 * time.Hour) // 14:00, two meetings at the same start
	r.p.set(func(p *fakeProvider) {
		p.calendar = []meetingwire.Occurrence{
			occ("a_0", "", "Design", a, time.Hour, "100000001"),
			occ("b_0", "", "Hiring", b, time.Hour, "100000002"),
			occ("t1_0", "", "Sales", tie, time.Hour, "100000003"),
			occ("t2_0", "", "Support", tie, time.Hour, "100000004"),
		}
	})
	bb := r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "b_0"})
	r.clock.set(base.Add(time.Minute))
	ab := r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "a_0"})
	if !slices.Contains(ab.Overlaps, bb.ID) {
		t.Fatalf("booking shows no overlap: %+v", ab)
	}
	up, _ := r.svc.Upcoming(context.Background(), time.Time{}, 14)
	for _, ev := range up.Events {
		if ev.EventID == "b_0" && (ev.BookingID != bb.ID || !slices.Contains(ev.Overlaps, ab.ID)) {
			t.Fatalf("the listed meeting does not show the overlap: %+v", ev)
		}
	}

	r.at(a.Add(-4 * time.Minute))
	r.at(b.Add(-4 * time.Minute))
	joins := r.p.joined()
	if len(joins) != 1 || joins[0].Event != "a_0" {
		t.Fatalf("joins = %+v, want only the one that starts first", joins)
	}
	want := i18n.T(i18n.En, "hub-meetings.booking_skipped_overlap", i18n.Args{"meeting": "“Hiring”", "other": "“Design”"})
	if n := r.p.notices(); len(n) != 1 || n[0] != want {
		t.Fatalf("notices = %q, want %q", n, want)
	}

	// The same start: the one booked first wins.
	r.clock.set(base.Add(5 * time.Hour))
	first := r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "t2_0"})
	r.clock.set(base.Add(5*time.Hour + time.Minute))
	r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "t1_0"})
	r.at(tie.Add(-4 * time.Minute))
	joins = r.p.joined()
	if len(joins) != 2 || joins[1].Event != "t2_0" {
		t.Fatalf("joins = %+v, want the one booked first (%s)", joins, first.ID)
	}
}

func TestAnOverlapIsJoinedWhenTheFirstMeetingNoLongerHoldsTheAssistant(t *testing.T) {
	r := newRig(t)
	a := base.Add(2 * time.Hour)
	b := a.Add(30 * time.Minute)
	r.p.set(func(p *fakeProvider) {
		p.calendar = []meetingwire.Occurrence{occ("a_0", "", "Design", a, time.Hour, "100000001"), occ("b_0", "", "Hiring", b, time.Hour, "100000002")}
	})
	r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "a_0"})
	r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "b_0"})
	r.at(a.Add(-4 * time.Minute))
	r.p.set(func(p *fakeProvider) { p.holds["join-1"] = false }) // the first meeting ended early
	r.at(b.Add(-4 * time.Minute))
	if joins := r.p.joined(); len(joins) != 2 {
		t.Fatalf("joins = %+v, want both", joins)
	}
}

func TestSkipAndCancel(t *testing.T) {
	r := newRig(t)
	d1 := base.Add(2 * time.Hour)
	week := 7 * 24 * time.Hour
	r.p.set(func(p *fakeProvider) {
		p.state = meetingwire.MeetingJoinStateWaiting
		p.calendar = []meetingwire.Occurrence{
			occ("k_1", "k_0", "Sync", d1, time.Hour, "888888888"),
			occ("k_2", "k_0", "Sync", d1.Add(week), time.Hour, "888888888"),
			occ("k_3", "k_0", "Sync", d1.Add(2*week), time.Hour, "888888888"),
		}
	})
	b := r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "k_1", Repeat: meetingwire.MeetingBookingRepeatSeries})

	// Skip the next one: the following one is next.
	got, err := r.svc.Skip(context.Background(), b.ID, "")
	if err != nil || got.Next == nil || got.Next.EventID != "k_2" {
		t.Fatalf("Skip = %+v, %v; want k_2 next", got, err)
	}
	r.at(d1.Add(-4 * time.Minute))
	if n := len(r.p.joined()); n != 0 {
		t.Fatalf("joined a skipped occurrence")
	}
	// Handed over and waiting: skipping it stops the wait.
	r.at(d1.Add(week - 4*time.Minute))
	if n := len(r.p.joined()); n != 1 {
		t.Fatalf("joins = %d", n)
	}
	got, err = r.svc.Skip(context.Background(), b.ID, "k_2")
	if err != nil || got.Next == nil || got.Next.EventID != "k_3" || !slices.Contains(r.p.stopped, "join-1") {
		t.Fatalf("Skip of the waiting one = %+v, %v; stopped %v", got, err, r.p.stopped)
	}
	// Cancelling the series stops a wait it holds and leaves no booking.
	r.at(d1.Add(2*week - 4*time.Minute))
	left, err := r.svc.Cancel(context.Background(), b.ID)
	if err != nil || len(left.Bookings) != 0 || !slices.Contains(r.p.stopped, "join-2") {
		t.Fatalf("Cancel = %+v, %v; stopped %v", left, err, r.p.stopped)
	}
	if _, err := r.svc.Cancel(context.Background(), b.ID); !errors.Is(err, meetingwire.ErrNotFound) {
		t.Fatalf("cancelling again: %v", err)
	}
	once := r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", Input: "123 456 789", Start: r.clock.Now().Add(48 * time.Hour)})
	if _, err := r.svc.Skip(context.Background(), once.ID, ""); !errors.Is(err, meetingwire.ErrBadInput) {
		t.Fatalf("skipping a once booking: %v", err)
	}
}

func TestATypedMeetingIsBookedAtItsStart(t *testing.T) {
	r := newRig(t)
	start := base.Add(3 * time.Hour)
	b := r.book(t, meetingwire.MeetingBookingRequest{Input: "123-456-789", Start: start})
	if b.Provider != "fake" || b.MeetingDisplay != "123 456 789" || b.Next == nil || !b.Next.Start.Equal(start) || b.Title != "" {
		t.Fatalf("booking = %+v", b)
	}
	if again := r.book(t, meetingwire.MeetingBookingRequest{Input: "123456789", Start: start}); again.ID != b.ID {
		t.Fatalf("booking the same meeting again made another: %+v", again)
	}
	for _, bad := range []meetingwire.MeetingBookingRequest{
		{Input: "123456789"},                                        // no start
		{Input: "not a meeting", Start: start},                      // not a meeting
		{Input: "123456789", Start: base.Add(400 * 24 * time.Hour)}, // too far ahead
		{Input: "123456789", Start: start, Repeat: meetingwire.MeetingBookingRepeatSeries},
	} {
		if _, err := r.svc.Book(context.Background(), OwnerBooking(bad)); !errors.Is(err, meetingwire.ErrBadInput) {
			t.Errorf("Book(%+v) = %v, want ErrBadInput", bad, err)
		}
	}
	r.at(start.Add(-10 * time.Minute))
	if n := len(r.p.joined()); n != 0 {
		t.Fatalf("joined early")
	}
	r.at(start.Add(-4 * time.Minute))
	joins := r.p.joined()
	if len(joins) != 1 || joins[0].Meeting != "123456789" || joins[0].Event != "" {
		t.Fatalf("joins = %+v", joins)
	}
}

func TestBookingsGoWithTheProvidersAccountOrSwitch(t *testing.T) {
	r := newRig(t)
	r.p.set(func(p *fakeProvider) {
		p.calendar = []meetingwire.Occurrence{occ("x_0", "", "Board", base.Add(30*time.Hour), time.Hour, "999999999")}
	})
	r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "x_0"})

	// Left out of the build or switched off: kept untouched.
	r.host.mu.Lock()
	r.host.providers = nil
	r.host.mu.Unlock()
	r.at(base.Add(time.Hour))
	if !strings.Contains(r.host.stored(), "x_0") {
		t.Fatalf("a provider that is not here dropped its bookings: %s", r.host.stored())
	}
	r.host.mu.Lock()
	r.host.providers = []meetingwire.Provider{r.p}
	r.host.mu.Unlock()

	// Another account: dropped, quietly.
	r.p.set(func(p *fakeProvider) { p.owner = "acct-2" })
	if list := r.bookings(t); len(list) != 0 || strings.Contains(r.host.stored(), "x_0") {
		t.Fatalf("another account kept the bookings: %+v %s", list, r.host.stored())
	}
	if len(r.p.notices()) != 0 {
		t.Fatalf("someone was told: %v", r.p.notices())
	}

	// Joining turned off: dropped at the next sweep.
	r.p.set(func(p *fakeProvider) { p.owner = "acct-2" })
	r.book(t, meetingwire.MeetingBookingRequest{Provider: "fake", EventID: "x_0"})
	r.p.set(func(p *fakeProvider) { p.on = false })
	r.at(base.Add(2 * time.Hour))
	if strings.Contains(r.host.stored(), "x_0") {
		t.Fatalf("joining off kept the bookings: %s", r.host.stored())
	}
	if _, err := r.svc.Bookings(context.Background()); !errors.Is(err, meetingwire.ErrOff) {
		t.Fatalf("Bookings with no provider on: %v", err)
	}
}

func TestJoinNowByEventOrInput(t *testing.T) {
	r := newRig(t)
	r.p.set(func(p *fakeProvider) {
		p.calendar = []meetingwire.Occurrence{occ("n_0", "", "Now", base.Add(-10*time.Minute), time.Hour, "121212121")}
	})
	j, err := r.svc.Join(context.Background(), meetingwire.MeetingJoinRequest{Provider: "fake", EventID: "n_0"})
	if err != nil || j.State != meetingwire.MeetingJoinStateJoined || j.JoinID == "" {
		t.Fatalf("Join = %+v, %v", j, err)
	}
	if joins := r.p.joined(); joins[0].Meeting != "121212121" || joins[0].Background || !joins[0].GiveUp.Equal(base.Add(50*time.Minute)) {
		t.Fatalf("joins = %+v", joins)
	}
	if _, err := r.svc.Join(context.Background(), meetingwire.MeetingJoinRequest{Input: "https://example.com/nothing"}); !errors.Is(err, meetingwire.ErrBadInput) {
		t.Fatalf("a link no provider reads: %v", err)
	}
	if _, err := r.svc.Join(context.Background(), meetingwire.MeetingJoinRequest{Input: "343434343", Passcode: strings.Repeat("9", 65)}); !errors.Is(err, meetingwire.ErrBadInput) {
		t.Fatalf("a passcode the provider refuses: %v", err)
	}
	st, err := r.svc.JoinStatus(context.Background(), j.JoinID)
	if err != nil || st.JoinID != j.JoinID {
		t.Fatalf("JoinStatus = %+v, %v", st, err)
	}
	if _, err := r.svc.JoinStatus(context.Background(), "nope"); !errors.Is(err, meetingwire.ErrNotFound) {
		t.Fatalf("JoinStatus of an unknown join: %v", err)
	}
}

func TestNoProviderMeansOff(t *testing.T) {
	svc := New(&fakeHost{settings: map[string][]byte{}})
	svc.noLoop = true
	if svc.On() {
		t.Fatal("on without a provider")
	}
	if _, err := svc.Upcoming(context.Background(), time.Time{}, 14); !errors.Is(err, meetingwire.ErrOff) {
		t.Fatalf("Upcoming: %v", err)
	}
	if _, err := svc.Book(context.Background(), OwnerBooking(meetingwire.MeetingBookingRequest{Input: "123456789", Start: base})); !errors.Is(err, meetingwire.ErrOff) {
		t.Fatalf("Book: %v", err)
	}
}
