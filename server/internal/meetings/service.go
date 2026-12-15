// Package meetings is the assistant's online meetings at any provider (docs/protocol/protocol.md "Meetings: joining
// and booking ahead"): the owner's upcoming meetings from every provider's calendar, joining one now, and booking one
// ahead (one meeting, or every occurrence of a repeating one) that is joined when its time comes. It knows providers
// only through meetingwire.Provider; a build without a provider module lists none.
//
//   - A join only happens because the owner asked for it or booked it: never because the owner is in a meeting.
//   - Bookings are kept in the manager's settings (meetingwire.SettingBookings, the passcode sealed), with the
//     provider's account that booked and a source (owner, chat, rule: book takes any, the routes the owner's), and
//     survive a restart. A provider that turns joining off, or whose account changes, drops its bookings quietly; a
//     provider absent from the build or switched off keeps them untouched until it returns.
//   - Nothing happens until lead before a meeting starts. Then the booking is handed to the provider's join (Join,
//     Background): joined at once, or the provider's own wait until the meeting ends, which tells the owner itself if
//     it fails.
//   - The calendar is read again every refresh while calendar bookings are kept, and shortly before each is handed over,
//     so a moved meeting is followed, a cancelled one dropped (the owner is told), and the meeting reference is the one
//     the calendar gives then.
//   - A series booking joins every occurrence of its repeating event that was not handed over or skipped. A moved
//     occurrence keeps its id and is joined at its new time; a cancelled one is passed; one the owner declined is
//     passed (declining one is not leaving the series). With none in the calendar view the series' own occurrences are
//     asked (Series): none ahead, or the series gone (deleted, or the owner left it), ends the booking and tells the
//     owner.
//   - The assistant can be in one meeting at a time per provider. Of two booked meetings that overlap, the one that
//     starts first is joined (at the same start, the one booked first): when the other's turn comes while the assistant
//     still waits for or is in the first (Provider.Holds), the other is skipped and the owner told on the provider's
//     channel.
//
// The logs name a booking by its id and never carry a title, a meeting reference, a link or a passcode.
//
//persona:layer application
package meetings

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/meetingwire"
)

const (
	defaultLead      = 5 * time.Minute      // a booked meeting is handed to the join this long before it starts
	refresh          = 15 * time.Minute     // the calendar is read again at least this often for calendar bookings
	fresh            = 2 * time.Minute      // a due calendar booking read longer ago is read again before hand-over
	calendarBack     = 12 * time.Hour       // a meeting going on now started before now
	bookingWindow    = 38 * 24 * time.Hour  // the calendar view the bookings read (under 40 days with calendarBack)
	seriesHorizon    = 729 * 24 * time.Hour // how far ahead a series' own occurrences are asked (under 2 years)
	seriesCheckEvery = 6 * time.Hour        // a series whose next is beyond the view asks again this often
	typedLength      = time.Hour            // a typed meeting is taken to last this long, for overlaps
	maxAhead         = 366 * 24 * time.Hour // the latest a booking or a calendar page may start
	maxBookings      = 100                  // the most bookings the owner keeps
	maxDone          = 100                  // the most handed-over or skipped occurrences a series remembers
	doneKeep         = 48 * time.Hour       // and for how long past their start
	defaultDays      = 14                   // the calendar page's default length
	maxDays          = 38                   // and its longest
	maxListed        = 300                  // the most meetings one page lists
	maxCached        = 1000                 // the most calendar occurrences kept for the picks
	heldPoll         = time.Minute          // a join handed over is asked where it is this often
	callTimeout      = 20 * time.Second     // one provider call of a sweep
	saveTimeout      = 10 * time.Second     // one save of the bookings
	bookingsKey      = meetingwire.SettingBookings
	retryUnread      = time.Minute // a series whose next is to be read is tried again this soon
	minLoopWait      = time.Second
)

// Host is what the meetings layer asks of its manager (extmgr): the providers of this build that are switched on, the
// settings store and its sealing, the owner's language and the log.
type Host interface {
	Providers() []meetingwire.Provider
	Setting(ctx context.Context, key string, out any) (bool, error)
	PutSetting(ctx context.Context, key string, v any) error
	SealSecret(plain string) (string, error)
	OpenSecret(sealed string) (string, error)
	UserLang() i18n.Lang
	Logf(format string, args ...any)
}

// Service is the meetings layer of one manager.
type Service struct {
	host Host

	clockMu sync.Mutex // the clock and the lead, apart from mu so a caller that holds mu reads them
	now     func() time.Time
	lead    time.Duration

	mu       sync.Mutex
	loaded   bool
	bookings map[meetingwire.MeetingBookingID]*booking
	// events are the calendar occurrences last read, by provider and id, for the joins and bookings picked from them.
	events map[eventKey]meetingwire.Occurrence
	// read and tried are when each provider's calendar was last read, and last tried, for the bookings.
	read  map[meetingwire.MeetingProviderID]time.Time
	tried map[meetingwire.MeetingProviderID]time.Time

	sweepMu sync.Mutex // one sweep or owner's change of the bookings at a time
	saveMu  sync.Mutex // saves land in order
	kick    chan struct{}
	noLoop  bool // tests drive the sweeps
	wg      sync.WaitGroup
}

type eventKey struct {
	provider meetingwire.MeetingProviderID
	event    meetingwire.MeetingEventID
}

// New is the meetings layer over host.
func New(host Host) *Service {
	return &Service{host: host, now: time.Now, kick: make(chan struct{}, 1),
		events: map[eventKey]meetingwire.Occurrence{}, read: map[meetingwire.MeetingProviderID]time.Time{},
		tried: map[meetingwire.MeetingProviderID]time.Time{}}
}

// SetClock replaces the clock (tests).
func (s *Service) SetClock(now func() time.Time) {
	s.clockMu.Lock()
	s.now = now
	s.clockMu.Unlock()
}

// SetLead replaces how long before its start a booked meeting is handed to the join (tests).
func (s *Service) SetLead(d time.Duration) {
	s.clockMu.Lock()
	s.lead = d
	s.clockMu.Unlock()
}

func (s *Service) clock() time.Time {
	s.clockMu.Lock()
	now := s.now
	s.clockMu.Unlock()
	return now().UTC()
}

func (s *Service) leadTime() time.Duration {
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	if s.lead > 0 {
		return s.lead
	}
	return defaultLead
}

func (s *Service) logf(format string, args ...any) { s.host.Logf("meetings: "+format, args...) }

// providers are the providers that can join meetings here now, by id.
func (s *Service) providers() []meetingwire.Provider {
	var out []meetingwire.Provider
	for _, p := range s.host.Providers() {
		if p == nil {
			continue
		}
		if _, on := p.Owner(); on {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b meetingwire.Provider) int { return strings.Compare(string(a.ID()), string(b.ID())) })
	return out
}

// provider is the provider id names while it can join meetings here; nil otherwise.
func (s *Service) provider(id meetingwire.MeetingProviderID) meetingwire.Provider {
	for _, p := range s.providers() {
		if p.ID() == id {
			return p
		}
	}
	return nil
}

// On reports whether some provider can join meetings here now (the hello's meetings_join).
func (s *Service) On() bool { return s != nil && len(s.providers()) > 0 }

// Start reads the kept bookings and starts the loop that hands them over when their time comes, until ctx ends.
func (s *Service) Start(ctx context.Context) {
	s.load(ctx)
	s.mu.Lock()
	off := s.noLoop
	s.mu.Unlock()
	if off {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			wake := s.Sweep(ctx)
			wait := refresh
			if !wake.IsZero() {
				wait = min(wait, max(wake.Sub(s.clock()), minLoopWait))
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			case <-s.kick:
				timer.Stop()
			}
		}
	}()
}

// Wait waits for the loop to end (after Start's ctx ended) or ctx.
func (s *Service) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Kick wakes the loop: a booking changed, or a provider's owner or switch did (the manager's pairing and unpairing).
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// ---- the calendar ----

// Upcoming is the owner's online meetings at every provider whose calendar is ready that overlap from..from+days
// (GET /api/v1/meetings/upcoming), with each one's bookings. meetingwire.ErrOff: no provider can join meetings here.
func (s *Service) Upcoming(ctx context.Context, from time.Time, days int) (meetingwire.MeetingsUpcoming, error) {
	out := meetingwire.MeetingsUpcoming{Providers: []meetingwire.MeetingProviderStatus{}, Events: []meetingwire.MeetingOccurrence{}}
	providers := s.providers()
	if len(providers) == 0 {
		return out, meetingwire.ErrOff
	}
	s.load(ctx)
	if days <= 0 {
		days = defaultDays
	}
	days = min(days, maxDays)
	now := s.clock()
	first := from.IsZero() || !from.After(now)
	start := now
	if !first {
		start = from.UTC()
		if latest := now.Add(maxAhead); start.After(latest) {
			start = latest
		}
	}
	horizon := start.Add(time.Duration(days) * 24 * time.Hour)
	readFrom := start
	if first {
		readFrom = now.Add(-calendarBack)
	}
	out.Until = horizon
	var listed []meetingwire.Occurrence
	var providerOf []meetingwire.MeetingProviderID
	var failed error
	for _, p := range providers {
		cal, err := p.Calendar(ctx, readFrom, horizon)
		if errors.Is(err, meetingwire.ErrOff) {
			continue
		}
		if err != nil {
			failed = err
			s.logf("reading the %s calendar: %v", p.ID(), err)
			continue
		}
		out.Providers = append(out.Providers, meetingwire.MeetingProviderStatus{Provider: p.ID(), Calendar: cal.Access,
			GrantPending: cal.GrantPending, GrantLink: cal.GrantLink})
		if cal.Access != meetingwire.MeetingCalendarAccessReady {
			continue
		}
		s.cache(p.ID(), cal.Occurrences, !first)
		for _, o := range cal.Occurrences {
			if !o.End.After(start) || !o.Start.Before(horizon) {
				continue
			}
			listed = append(listed, o)
			providerOf = append(providerOf, p.ID())
		}
	}
	if len(out.Providers) == 0 && failed != nil {
		return out, fmt.Errorf("%w: %w", errCalendar, failed)
	}
	for i, o := range listed {
		ev := meetingwire.MeetingOccurrence{Provider: providerOf[i], EventID: o.Event, Title: o.Title, Start: o.Start, End: o.End,
			MeetingDisplay: o.Display, IsOrganizer: o.IsOrganizer, OrganizerName: o.OrganizerName, InProgress: !o.Start.After(now),
			Private: o.Private, Repeating: o.Series != ""}
		out.Events = append(out.Events, ev)
	}
	s.markBooked(out.Events, listed, now)
	slices.SortStableFunc(out.Events, func(a, b meetingwire.MeetingOccurrence) int {
		if c := a.Start.Compare(b.Start); c != 0 {
			return c
		}
		return strings.Compare(string(a.EventID), string(b.EventID))
	})
	out.Events = out.Events[:min(len(out.Events), maxListed)]
	return out, nil
}

// errCalendar: no provider's calendar could be read; 502 calendar_failed.
var errCalendar = errors.New("the calendar could not be read")

// ErrCalendar reports whether err is a calendar that could not be read (502 calendar_failed).
func ErrCalendar(err error) bool { return errors.Is(err, errCalendar) }

// cache keeps occurrences of provider for the picks (a later page adds to what the first read).
func (s *Service) cache(provider meetingwire.MeetingProviderID, occurrences []meetingwire.Occurrence, add bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !add || len(s.events)+len(occurrences) > maxCached {
		for k := range s.events {
			if k.provider == provider {
				delete(s.events, k)
			}
		}
	}
	for _, o := range occurrences {
		if len(s.events) >= maxCached {
			break
		}
		s.events[eventKey{provider, o.Event}] = o
	}
}

// occurrence is the calendar occurrence provider and id name, as last read, or read now when it is not there.
func (s *Service) occurrence(ctx context.Context, p meetingwire.Provider, id meetingwire.MeetingEventID) (meetingwire.Occurrence, bool) {
	lookup := func() (meetingwire.Occurrence, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		o, ok := s.events[eventKey{p.ID(), id}]
		return o, ok
	}
	if o, ok := lookup(); ok {
		return o, true
	}
	now := s.clock()
	cal, err := p.Calendar(ctx, now.Add(-calendarBack), now.Add(bookingWindow))
	if err != nil || cal.Access != meetingwire.MeetingCalendarAccessReady {
		return meetingwire.Occurrence{}, false
	}
	s.cache(p.ID(), cal.Occurrences, false)
	return lookup()
}

// AskCalendarGrant starts the owner's one-tap calendar authorization at provider (POST
// /api/v1/meetings/calendar-grant).
func (s *Service) AskCalendarGrant(ctx context.Context, provider meetingwire.MeetingProviderID) (meetingwire.MeetingCalendarGrant, error) {
	p := s.provider(provider)
	if p == nil {
		if len(s.providers()) == 0 {
			return meetingwire.MeetingCalendarGrant{}, meetingwire.ErrOff
		}
		return meetingwire.MeetingCalendarGrant{}, meetingwire.ErrNotFound
	}
	link, err := p.AskCalendarGrant(ctx)
	if err != nil {
		return meetingwire.MeetingCalendarGrant{}, err
	}
	return meetingwire.MeetingCalendarGrant{Link: link}, nil
}

// ---- joining now ----

// Join sends the assistant into a meeting now (POST /api/v1/meetings/join): a calendar occurrence, or a pasted link or
// typed number of whichever provider reads it.
func (s *Service) Join(ctx context.Context, req meetingwire.MeetingJoinRequest) (meetingwire.MeetingJoin, error) {
	providers := s.providers()
	if len(providers) == 0 {
		return meetingwire.MeetingJoin{}, meetingwire.ErrOff
	}
	p, order, err := s.order(ctx, providers, req.Provider, req.EventID, req.Input, req.Passcode)
	if err != nil {
		return meetingwire.MeetingJoin{}, err
	}
	return p.Join(ctx, order)
}

// order is the provider and the join order of a calendar occurrence (provider, event) or a typed meeting (input).
func (s *Service) order(ctx context.Context, providers []meetingwire.Provider, provider meetingwire.MeetingProviderID,
	event meetingwire.MeetingEventID, input, passcode string) (meetingwire.Provider, meetingwire.JoinOrder, error) {
	passcode = strings.TrimSpace(passcode)
	if strings.TrimSpace(string(event)) != "" {
		p := s.provider(provider)
		if p == nil {
			return nil, meetingwire.JoinOrder{}, meetingwire.ErrNotFound
		}
		if err := p.CheckPasscode(passcode); err != nil {
			return nil, meetingwire.JoinOrder{}, meetingwire.ErrBadInput
		}
		o, ok := s.occurrence(ctx, p, event)
		if !ok || !o.End.After(s.clock()) {
			return nil, meetingwire.JoinOrder{}, meetingwire.ErrNotFound
		}
		return p, meetingwire.JoinOrder{Meeting: o.Meeting, Passcode: passcode, Event: o.Event, Title: o.Title,
			Organizer: o.IsOrganizer, GiveUp: o.End}, nil
	}
	for _, p := range providers {
		if provider != "" && p.ID() != provider {
			continue
		}
		meeting, _, ok := p.ParseMeeting(input)
		if !ok {
			continue
		}
		if err := p.CheckPasscode(passcode); err != nil {
			return nil, meetingwire.JoinOrder{}, meetingwire.ErrBadInput
		}
		return p, meetingwire.JoinOrder{Meeting: meeting, Passcode: passcode}, nil
	}
	return nil, meetingwire.JoinOrder{}, meetingwire.ErrBadInput
}

// JoinStatus is where a join is (GET /api/v1/meetings/joins/{id}).
func (s *Service) JoinStatus(ctx context.Context, id meetingwire.MeetingJoinID) (meetingwire.MeetingJoin, error) {
	providers := s.providers()
	if len(providers) == 0 {
		return meetingwire.MeetingJoin{}, meetingwire.ErrOff
	}
	for _, p := range providers {
		if j, ok := p.JoinStatus(ctx, id); ok {
			return j, nil
		}
	}
	return meetingwire.MeetingJoin{}, meetingwire.ErrNotFound
}

// StopJoin stops a wait the owner no longer wants (DELETE /api/v1/meetings/joins/{id}) and answers where it is.
func (s *Service) StopJoin(ctx context.Context, id meetingwire.MeetingJoinID) (meetingwire.MeetingJoin, error) {
	providers := s.providers()
	if len(providers) == 0 {
		return meetingwire.MeetingJoin{}, meetingwire.ErrOff
	}
	for _, p := range providers {
		if _, ok := p.JoinStatus(ctx, id); ok {
			p.StopJoin(ctx, id)
			j, _ := p.JoinStatus(ctx, id)
			return j, nil
		}
	}
	return meetingwire.MeetingJoin{}, meetingwire.ErrNotFound
}

// newID is a fresh random id (a UUID).
func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
