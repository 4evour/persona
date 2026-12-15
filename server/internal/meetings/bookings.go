package meetings

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/meetingwire"
)

// booking is one meeting the owner booked the assistant into ahead, or a whole repeating series of them, as the
// manager's settings keep it.
type booking struct {
	ID       meetingwire.MeetingBookingID     `json:"id"`
	Provider meetingwire.MeetingProviderID    `json:"provider"`
	Repeat   meetingwire.MeetingBookingRepeat `json:"repeat"`
	Source   meetingwire.MeetingBookingSource `json:"source"`
	Owner    string                           `json:"owner"` // the provider's account that booked
	Created  time.Time                        `json:"created"`
	// Event is a once booking's calendar occurrence ("" for a typed meeting); Series the repeating event a series
	// booking joins (and the one a once booking's occurrence is of).
	Event       meetingwire.MeetingEventID  `json:"event,omitempty"`
	Series      meetingwire.MeetingSeriesID `json:"series,omitempty"`
	Meeting     string                      `json:"meeting,omitempty"` // the provider's reference, as typed or last read
	Display     string                      `json:"display,omitempty"`
	PasscodeEnc string                      `json:"passcode_enc,omitempty"`
	Title       string                      `json:"title,omitempty"`
	Private     bool                        `json:"private,omitempty"`
	Organizer   bool                        `json:"organizer,omitempty"`
	// Next is the next meeting it joins (no start: none known yet); Held the one it handed to the join, until that
	// join fails or is cancelled or the meeting's end passes.
	Next bookedMeeting `json:"next,omitzero"`
	Held bookedMeeting `json:"held,omitzero"`
	// Done are a series' occurrences handed over or skipped (by the owner, the overlap rule or a decline).
	Done []bookedMeeting `json:"done,omitempty"`
	// Read is when the calendar last said Next; SeriesRead when the series' own occurrences were last asked for.
	Read       time.Time `json:"read,omitzero"`
	SeriesRead time.Time `json:"series_read,omitzero"`

	passcode string // opened from PasscodeEnc
}

// bookedMeeting is one meeting of a booking: its occurrence ("" for a typed meeting), its time as last read (no end
// for a typed meeting) and the join it was handed to.
type bookedMeeting struct {
	Event meetingwire.MeetingEventID `json:"event,omitempty"`
	Start time.Time                  `json:"start,omitzero"`
	End   time.Time                  `json:"end,omitzero"`
	Join  meetingwire.MeetingJoinID  `json:"join,omitempty"`
}

func (m bookedMeeting) known() bool { return !m.Start.IsZero() }

// until is when the meeting ends: its end, or typedLength past the start of a typed one.
func (m bookedMeeting) until() time.Time {
	if !m.End.IsZero() {
		return m.End
	}
	return m.Start.Add(typedLength)
}

// overlaps reports whether m and o are both known and share some time.
func (m bookedMeeting) overlaps(o bookedMeeting) bool {
	return m.known() && o.known() && m.Start.Before(o.until()) && o.Start.Before(m.until())
}

func (b *booking) calendar() bool { return b.Event != "" || b.series() }
func (b *booking) series() bool   { return b.Repeat == meetingwire.MeetingBookingRepeatSeries }

// shown is the meeting b's view shows: the one handed over while it lasts, else the next.
func (b *booking) shown(now time.Time) bookedMeeting {
	if b.Held.Join != "" && b.Held.until().After(now) {
		return b.Held
	}
	return b.Next
}

// done reports whether occurrence id of a series was handed over or skipped.
func (b *booking) done(id meetingwire.MeetingEventID) bool {
	return slices.ContainsFunc(b.Done, func(m bookedMeeting) bool { return m.Event == id })
}

// markDone remembers m as handed over or skipped, dropping those long past and the oldest past maxDone.
func (b *booking) markDone(m bookedMeeting, now time.Time) {
	if m.Event == "" || b.done(m.Event) {
		return
	}
	b.Done = slices.DeleteFunc(b.Done, func(d bookedMeeting) bool { return d.known() && now.Sub(d.Start) > doneKeep })
	b.Done = append(b.Done, bookedMeeting{Event: m.Event, Start: m.Start})
	if len(b.Done) > maxDone {
		b.Done = b.Done[len(b.Done)-maxDone:]
	}
}

// apply makes o (as the calendar gives it now) b's next meeting.
func (b *booking) apply(o meetingwire.Occurrence, now time.Time) {
	b.Next = bookedMeeting{Event: o.Event, Start: o.Start.UTC(), End: o.End.UTC()}
	b.Meeting, b.Display, b.Title, b.Private, b.Organizer, b.Read = o.Meeting, o.Display, o.Title, o.Private, o.IsOrganizer, now
}

// BookingInput is one booking asked for and by whom: the owner's route, and the assistant's chat tool and the owner's
// auto-join rules (their sources), all call Book with it.
type BookingInput struct {
	source   meetingwire.MeetingBookingSource
	provider meetingwire.MeetingProviderID
	event    meetingwire.MeetingEventID
	repeat   meetingwire.MeetingBookingRepeat
	input    string
	start    time.Time
	passcode string
}

// OwnerBooking is what the owner's route books (POST /api/v1/meetings/bookings).
func OwnerBooking(req meetingwire.MeetingBookingRequest) BookingInput {
	return Booking(meetingwire.MeetingBookingSourceOwner, req)
}

// Booking is req booked by source (the chat tool's and the rules' way in).
func Booking(source meetingwire.MeetingBookingSource, req meetingwire.MeetingBookingRequest) BookingInput {
	return BookingInput{source: source, provider: req.Provider, event: req.EventID, repeat: req.Repeat, input: req.Input,
		start: req.Start, passcode: req.Passcode}
}

// ---- the owner's routes ----

// Bookings is every booking of the providers that can join meetings here (GET /api/v1/meetings/bookings), by the start
// of its next meeting.
func (s *Service) Bookings(ctx context.Context) (meetingwire.MeetingBookings, error) {
	if !s.On() {
		return meetingwire.MeetingBookings{Bookings: []meetingwire.MeetingBooking{}}, meetingwire.ErrOff
	}
	s.load(ctx)
	s.dropStale(ctx)
	return s.view(), nil
}

// Book books a meeting (POST /api/v1/meetings/bookings, and the chat's and the rules' sources): a calendar occurrence,
// every occurrence of its repeating event, or a typed meeting at a start. Booking what is booked already answers that
// booking. A meeting that starts within the lead (or is going on) is handed to the join at once.
func (s *Service) Book(ctx context.Context, in BookingInput) (meetingwire.MeetingBooking, error) {
	var none meetingwire.MeetingBooking
	providers := s.providers()
	if len(providers) == 0 {
		return none, meetingwire.ErrOff
	}
	repeat := in.repeat
	if repeat == "" {
		repeat = meetingwire.MeetingBookingRepeatOnce
	}
	if !repeat.Valid() || !in.source.Valid() {
		return none, meetingwire.ErrBadInput
	}
	s.load(ctx)
	now := s.clock()
	p, order, err := s.order(ctx, providers, in.provider, in.event, in.input, in.passcode)
	if err != nil {
		return none, err
	}
	owner, on := p.Owner()
	if !on || owner == "" {
		return none, meetingwire.ErrOff
	}
	b := &booking{ID: meetingwire.MeetingBookingID(newID()), Provider: p.ID(), Repeat: repeat, Source: in.source, Owner: owner,
		Created: now, Meeting: order.Meeting, passcode: order.Passcode}
	if order.Event != "" {
		o, _ := s.occurrence(ctx, p, order.Event)
		if b.series() && o.Series == "" {
			return none, meetingwire.ErrBadInput
		}
		b.apply(o, now)
		b.Series = o.Series
		if !b.series() {
			b.Event = o.Event
		}
	} else {
		if b.series() || in.start.IsZero() || in.start.After(now.Add(maxAhead)) || !in.start.Add(typedLength).After(now) {
			return none, meetingwire.ErrBadInput
		}
		_, display, _ := p.ParseMeeting(in.input)
		b.Display, b.Next = display, bookedMeeting{Start: in.start.UTC()}
	}

	s.sweepMu.Lock()
	s.mu.Lock()
	if same := s.sameLocked(b); same != nil {
		if b.passcode != "" {
			same.passcode = b.passcode // used from its next hand-over
		}
		v := s.viewLocked(same, now)
		s.mu.Unlock()
		s.sweepMu.Unlock()
		s.save(ctx)
		return v, nil
	}
	if len(s.bookings) >= maxBookings {
		s.mu.Unlock()
		s.sweepMu.Unlock()
		return none, meetingwire.ErrBadInput
	}
	if s.bookings == nil {
		s.bookings = map[meetingwire.MeetingBookingID]*booking{}
	}
	if b.series() {
		for id, o := range s.bookings { // the once bookings of its occurrences fold into it
			if !o.series() && o.Provider == b.Provider && o.Series == b.Series && o.Held.Join == "" {
				delete(s.bookings, id)
			}
		}
	}
	s.bookings[b.ID] = b
	s.mu.Unlock()
	s.logf("booked %s (%s, %s, %s)", b.ID, b.Provider, b.Repeat, b.Source)
	s.save(ctx)
	s.sweepLocked(ctx) // one that starts soon is handed over now
	s.sweepMu.Unlock()
	s.Kick()

	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.bookings[b.ID]; cur != nil {
		return s.viewLocked(cur, s.clock()), nil
	}
	return s.viewLocked(b, now), nil // handed over and over already (it failed at once: the owner was told)
}

// sameLocked is the booking that already covers what b would (s.mu held); nil when none.
func (s *Service) sameLocked(b *booking) *booking {
	for _, o := range s.bookings {
		if o.Provider != b.Provider {
			continue
		}
		switch {
		case b.series() && o.series() && o.Series == b.Series:
			return o
		case !b.series() && b.Event != "" && (o.Event == b.Event || (o.series() && b.Series != "" && o.Series == b.Series && !o.done(b.Next.Event))):
			return o
		case !b.calendar() && !o.calendar() && o.Meeting == b.Meeting && o.Next.Start.Equal(b.Next.Start):
			return o
		}
	}
	return nil
}

// Cancel cancels a booking, a whole series for a series booking (DELETE /api/v1/meetings/bookings/{id}), stopping a
// wait it was handed to (a meeting the assistant is in goes on), and answers the bookings left.
func (s *Service) Cancel(ctx context.Context, id meetingwire.MeetingBookingID) (meetingwire.MeetingBookings, error) {
	if !s.On() {
		return meetingwire.MeetingBookings{}, meetingwire.ErrOff
	}
	s.load(ctx)
	s.sweepMu.Lock()
	s.mu.Lock()
	b := s.bookings[id]
	if b == nil {
		s.mu.Unlock()
		s.sweepMu.Unlock()
		return meetingwire.MeetingBookings{}, meetingwire.ErrNotFound
	}
	delete(s.bookings, id)
	held, provider := b.Held.Join, b.Provider
	s.mu.Unlock()
	s.sweepMu.Unlock()
	s.logf("the owner cancelled booking %s", id)
	if p := s.provider(provider); p != nil && held != "" {
		p.StopJoin(ctx, held)
	}
	s.save(ctx)
	s.Kick()
	return s.view(), nil
}

// Skip skips one occurrence of a series booking, the one event names or its next (POST
// /api/v1/meetings/bookings/{id}/skip), stopping a wait it was handed to, and answers the booking with its next meeting.
func (s *Service) Skip(ctx context.Context, id meetingwire.MeetingBookingID, event meetingwire.MeetingEventID) (meetingwire.MeetingBooking, error) {
	if !s.On() {
		return meetingwire.MeetingBooking{}, meetingwire.ErrOff
	}
	s.load(ctx)
	now := s.clock()
	s.sweepMu.Lock()
	s.mu.Lock()
	b := s.bookings[id]
	if b == nil || !b.series() {
		s.mu.Unlock()
		s.sweepMu.Unlock()
		if b == nil {
			return meetingwire.MeetingBooking{}, meetingwire.ErrNotFound
		}
		return meetingwire.MeetingBooking{}, meetingwire.ErrBadInput
	}
	skip := bookedMeeting{Event: meetingwire.MeetingEventID(strings.TrimSpace(string(event)))}
	if shown := b.shown(now); skip.Event == "" || skip.Event == shown.Event {
		skip = shown
	} else if o, ok := s.events[eventKey{b.Provider, skip.Event}]; ok {
		skip.Start = o.Start.UTC()
	}
	var stop meetingwire.MeetingJoinID
	if skip.Event != "" {
		b.markDone(skip, now)
		if b.Held.Event == skip.Event && b.Held.Join != "" {
			stop, b.Held = b.Held.Join, bookedMeeting{}
		}
		if b.Next.Event == skip.Event {
			b.Next, b.Read = bookedMeeting{}, time.Time{} // the next one is read again, now
			delete(s.tried, b.Provider)
		}
	}
	provider := b.Provider
	s.mu.Unlock()
	if skip.Event != "" {
		s.logf("the owner skipped one meeting of booking %s", id)
	}
	if p := s.provider(provider); p != nil && stop != "" {
		p.StopJoin(ctx, stop)
	}
	s.save(ctx)
	s.sweepLocked(ctx) // its next one, from the calendar
	s.sweepMu.Unlock()
	s.Kick()
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.bookings[id]; cur != nil {
		return s.viewLocked(cur, s.clock()), nil
	}
	return s.viewLocked(b, now), nil // that was its last occurrence: the series booking ended (the owner was told)
}

// ---- views ----

// view is every booking of a provider that can join meetings here, by its next meeting's start.
func (s *Service) view() meetingwire.MeetingBookings {
	on := map[meetingwire.MeetingProviderID]bool{}
	for _, p := range s.providers() {
		on[p.ID()] = true
	}
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := meetingwire.MeetingBookings{Bookings: make([]meetingwire.MeetingBooking, 0, len(s.bookings))}
	for _, b := range s.bookings {
		if on[b.Provider] {
			out.Bookings = append(out.Bookings, s.viewLocked(b, now))
		}
	}
	slices.SortFunc(out.Bookings, func(a, b meetingwire.MeetingBooking) int {
		switch {
		case a.Next == nil && b.Next == nil:
		case a.Next == nil:
			return 1
		case b.Next == nil:
			return -1
		default:
			if c := a.Next.Start.Compare(b.Next.Start); c != 0 {
				return c
			}
		}
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
	return out
}

// viewLocked is b as the owner sees it (s.mu held), with the other bookings of its provider whose meeting overlaps.
func (s *Service) viewLocked(b *booking, now time.Time) meetingwire.MeetingBooking {
	v := meetingwire.MeetingBooking{ID: b.ID, Provider: b.Provider, Repeat: b.Repeat, Source: b.Source, Title: b.Title,
		Private: b.Private, MeetingDisplay: b.Display, CreatedAt: b.Created}
	m := b.shown(now)
	if !m.known() {
		return v
	}
	v.Next = &meetingwire.MeetingBookingOccurrence{EventID: m.Event, Start: m.Start, End: m.End, JoinID: m.Join}
	for _, o := range s.bookings {
		if o.ID != b.ID && o.Provider == b.Provider && o.shown(now).overlaps(m) {
			v.Overlaps = append(v.Overlaps, o.ID)
		}
	}
	slices.Sort(v.Overlaps)
	return v
}

// markBooked notes on the listed meetings (events, read as listed) the booking that covers each and the other bookings
// whose meeting overlaps it, by provider.
func (s *Service) markBooked(events []meetingwire.MeetingOccurrence, listed []meetingwire.Occurrence, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.bookings) == 0 {
		return
	}
	covering := func(provider meetingwire.MeetingProviderID, o meetingwire.Occurrence) *booking {
		for _, b := range s.bookings {
			if b.Provider != provider {
				continue
			}
			if (b.Event != "" && b.Event == o.Event) || (b.Held.Join != "" && b.Held.Event == o.Event) ||
				(b.series() && o.Series != "" && b.Series == o.Series && !b.done(o.Event) && !o.Declined) {
				return b
			}
		}
		return nil
	}
	type held struct {
		provider meetingwire.MeetingProviderID
		meeting  bookedMeeting
		by       meetingwire.MeetingBookingID
	}
	var booked []held
	for i, o := range listed {
		if b := covering(events[i].Provider, o); b != nil {
			booked = append(booked, held{events[i].Provider, bookedMeeting{Event: o.Event, Start: o.Start, End: o.End}, b.ID})
		}
	}
	for _, b := range s.bookings {
		if m := b.shown(now); !b.calendar() && m.known() {
			booked = append(booked, held{b.Provider, m, b.ID})
		}
	}
	for i, o := range listed {
		own := covering(events[i].Provider, o)
		if own != nil {
			events[i].BookingID = own.ID
		}
		me := bookedMeeting{Event: o.Event, Start: o.Start, End: o.End}
		for _, h := range booked {
			if h.provider != events[i].Provider || h.meeting.Event == o.Event || (own != nil && h.by == own.ID) ||
				!h.meeting.overlaps(me) || slices.Contains(events[i].Overlaps, h.by) {
				continue
			}
			events[i].Overlaps = append(events[i].Overlaps, h.by)
		}
	}
}

// ---- keeping them ----

// load reads the kept bookings once.
func (s *Service) load(ctx context.Context) {
	s.mu.Lock()
	if s.loaded {
		s.mu.Unlock()
		return
	}
	s.loaded = true
	s.mu.Unlock()
	var kept []booking
	if found, err := s.host.Setting(ctx, bookingsKey, &kept); err != nil {
		s.logf("reading the bookings: %v", err)
		return
	} else if !found {
		return
	}
	loaded := map[meetingwire.MeetingBookingID]*booking{}
	for i := range kept {
		b := kept[i]
		if b.ID == "" || b.Provider == "" || !b.Repeat.Valid() {
			continue
		}
		if b.PasscodeEnc != "" {
			if pw, err := s.host.OpenSecret(b.PasscodeEnc); err != nil {
				// Kept sealed as it is (the next save keeps it): a later key may open it; the join tries without.
				s.logf("opening booking %s's passcode: %v", b.ID, err)
			} else {
				b.passcode = pw
			}
		}
		loaded[b.ID] = &b
	}
	s.mu.Lock()
	if s.bookings == nil {
		s.bookings = map[meetingwire.MeetingBookingID]*booking{}
	}
	for id, b := range loaded {
		if s.bookings[id] == nil {
			s.bookings[id] = b
		}
	}
	s.mu.Unlock()
}

// save keeps the bookings (passcodes sealed). Saves are serialized from the snapshot to the write.
func (s *Service) save(ctx context.Context) {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	kept := make([]booking, 0, len(s.bookings))
	for _, b := range s.bookings {
		k := *b
		k.Done = slices.Clone(b.Done)
		if b.passcode != "" {
			sealed, err := s.host.SealSecret(b.passcode)
			if err != nil {
				continue // a passcode that cannot be sealed is not kept: the booking lives in memory only
			}
			k.PasscodeEnc = sealed
		}
		kept = append(kept, k)
	}
	s.mu.Unlock()
	slices.SortFunc(kept, func(a, b booking) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	if err := s.host.PutSetting(saveCtx, bookingsKey, kept); err != nil {
		s.logf("keeping the bookings: %v", err)
	}
}

// dropStale drops, quietly, the bookings of a provider that turned joining off or whose account changed (a provider
// absent from the build or switched off keeps its bookings untouched).
func (s *Service) dropStale(ctx context.Context) {
	state := map[meetingwire.MeetingProviderID]struct {
		owner string
		on    bool
	}{}
	for _, p := range s.host.Providers() {
		if p == nil {
			continue
		}
		owner, on := p.Owner()
		state[p.ID()] = struct {
			owner string
			on    bool
		}{owner, on}
	}
	s.mu.Lock()
	dropped := 0
	for id, b := range s.bookings {
		st, present := state[b.Provider]
		if !present {
			continue
		}
		if !st.on || (st.owner != "" && st.owner != b.Owner) {
			delete(s.bookings, id)
			dropped++
		}
	}
	s.mu.Unlock()
	if dropped > 0 {
		s.logf("dropped %d bookings of a provider that turned joining off or changed accounts", dropped)
		s.save(ctx)
	}
}

// ---- the sweep ----

// ending is a booking that ended or passed a meeting on its own in a sweep, and what the owner is told (an i18n key
// under hub-meetings; "" tells nobody).
type ending struct {
	b      booking
	notice string
	other  booking // the booking that won an overlap
}

// Sweep brings the bookings up to date with the calendars and hands over those whose time came; it answers when it
// wants to run next (zero: only when something changes).
func (s *Service) Sweep(ctx context.Context) time.Time {
	s.sweepMu.Lock()
	defer s.sweepMu.Unlock()
	return s.sweepLocked(ctx)
}

func (s *Service) sweepLocked(ctx context.Context) time.Time {
	s.load(ctx)
	s.dropStale(ctx)
	now := s.clock()
	lead := s.leadTime()
	byID := map[meetingwire.MeetingProviderID]meetingwire.Provider{}
	for _, p := range s.providers() {
		byID[p.ID()] = p
	}

	// Joins handed over that ended (failed or cancelled) let go; held meetings past their end let go; a once booking
	// whose meeting is over, or that holds nothing and has nothing next, ends.
	s.mu.Lock()
	type heldJoin struct {
		id       meetingwire.MeetingBookingID
		provider meetingwire.MeetingProviderID
		join     meetingwire.MeetingJoinID
	}
	var asks []heldJoin
	for id, b := range s.bookings {
		if b.Held.Join != "" && byID[b.Provider] != nil {
			asks = append(asks, heldJoin{id, b.Provider, b.Held.Join})
		}
	}
	s.mu.Unlock()
	over := map[meetingwire.MeetingJoinID]bool{}
	for _, a := range asks {
		if j, ok := byID[a.provider].JoinStatus(ctx, a.join); !ok || j.State == meetingwire.MeetingJoinStateFailed ||
			j.State == meetingwire.MeetingJoinStateCancelled {
			over[a.join] = true
		}
	}
	changed := false
	var ends []ending
	s.mu.Lock()
	for id, b := range s.bookings {
		if byID[b.Provider] == nil {
			continue // its provider is not here now: kept as it is
		}
		if b.Held.Join != "" && (over[b.Held.Join] || !b.Held.until().After(now)) {
			b.Held, changed = bookedMeeting{}, true
		}
		if !b.series() && b.Held.Join == "" && (!b.Next.known() || !b.Next.until().After(now)) {
			delete(s.bookings, id) // over, failed, cancelled, or missed while the manager was down
			changed = true
		}
	}
	// Which calendars to read: every refresh, or a due booking read too long ago, or one whose next is to be read.
	reads := map[meetingwire.MeetingProviderID]bool{}
	for _, b := range s.bookings {
		if byID[b.Provider] == nil || !b.calendar() {
			continue
		}
		due := b.Next.known() && !b.Next.Start.Add(-lead).After(now) && now.Sub(b.Read) > fresh
		unread := b.Read.IsZero() && now.Sub(s.tried[b.Provider]) >= retryUnread
		if now.Sub(s.read[b.Provider]) >= refresh || due || unread {
			reads[b.Provider] = true
		}
	}
	for id := range reads {
		s.tried[id] = now
	}
	s.mu.Unlock()

	views := map[meetingwire.MeetingProviderID][]meetingwire.Occurrence{}
	for id := range reads {
		p := byID[id]
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		cal, err := p.Calendar(callCtx, now.Add(-calendarBack), now.Add(bookingWindow))
		cancel()
		if err != nil || cal.Access != meetingwire.MeetingCalendarAccessReady {
			if err != nil {
				s.logf("reading the %s calendar for the bookings: %v", id, err)
			}
			continue // the bookings keep what they last read: a due one is still handed over
		}
		views[id] = cal.Occurrences
		s.mu.Lock()
		s.read[id] = now
		s.mu.Unlock()
		ends = append(ends, s.resolve(ctx, p, cal.Occurrences, now)...)
		changed = true
	}

	// Hand over those whose time came, the earliest first (at the same start, the one booked first).
	s.mu.Lock()
	var due []*booking
	for _, b := range s.bookings {
		if byID[b.Provider] != nil && b.Next.known() && !b.Next.Start.Add(-lead).After(now) {
			due = append(due, b)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(due, func(a, b *booking) int {
		if c := a.Next.Start.Compare(b.Next.Start); c != 0 {
			return c
		}
		return a.Created.Compare(b.Created)
	})
	for _, b := range due {
		if e, ok := s.handOver(ctx, byID[b.Provider], b, now); ok {
			ends = append(ends, e)
		}
		changed = true
	}
	if len(due) > 0 {
		for id, view := range views { // a series' next occurrence after the one handed over
			ends = append(ends, s.resolve(ctx, byID[id], view, now)...)
		}
	}

	if changed {
		s.save(ctx)
	}
	for _, e := range ends {
		s.tell(ctx, byID[e.b.Provider], e)
	}

	// The next run: a hand-over, a held join to ask about, or a calendar's next read.
	s.mu.Lock()
	defer s.mu.Unlock()
	var wake time.Time
	soonest := func(t time.Time) {
		if !t.IsZero() && (wake.IsZero() || t.Before(wake)) {
			wake = t
		}
	}
	for _, b := range s.bookings {
		if byID[b.Provider] == nil {
			continue
		}
		if b.Next.known() {
			soonest(b.Next.Start.Add(-lead))
		}
		if b.Held.Join != "" {
			soonest(b.Held.until())
			soonest(now.Add(heldPoll))
		}
		if b.calendar() {
			soonest(s.read[b.Provider].Add(refresh))
			if b.Read.IsZero() {
				retry := s.tried[b.Provider].Add(retryUnread)
				if retry.Before(now) {
					retry = now.Add(minLoopWait)
				}
				soonest(retry)
			}
		}
	}
	return wake
}

// resolve brings p's calendar bookings up to date with its calendar view (and a series without an occurrence in it
// with its own occurrences), answering those that end.
func (s *Service) resolve(ctx context.Context, p meetingwire.Provider, view []meetingwire.Occurrence, now time.Time) []ending {
	byEvent := map[meetingwire.MeetingEventID]meetingwire.Occurrence{}
	bySeries := map[meetingwire.MeetingSeriesID][]meetingwire.Occurrence{}
	for _, o := range view {
		byEvent[o.Event] = o
		if o.Series != "" {
			bySeries[o.Series] = append(bySeries[o.Series], o)
		}
	}
	windowEnd := now.Add(bookingWindow)
	var ends []ending
	var ask []meetingwire.MeetingBookingID

	s.mu.Lock()
	for id, b := range s.bookings {
		if b.Provider != p.ID() {
			continue
		}
		switch {
		case b.series():
			if next, ok := nextOccurrence(b, bySeries[b.Series], now); ok {
				b.apply(next, now)
				continue
			}
			// None in the view: its next is beyond it (as the series last said), or the one it had was cancelled or
			// moved, or the series is over. The series' own occurrences say which.
			beyond := b.Next.known() && !b.Next.Start.Before(windowEnd)
			if beyond && now.Sub(b.SeriesRead) < seriesCheckEvery {
				b.Read = now
				continue
			}
			if !beyond {
				b.Next = bookedMeeting{}
			}
			if now.Sub(b.SeriesRead) >= refresh {
				ask = append(ask, id)
			}
			b.Read = now
		case b.Event != "" && b.Next.known():
			o, found := byEvent[b.Event]
			switch {
			case !found && b.Next.Start.Before(windowEnd):
				// Not in the calendar any more (cancelled, deleted, or moved out of the window read).
				delete(s.bookings, id)
				ends = append(ends, ending{b: *b, notice: "booking_event_gone"})
			case !found:
			case o.Declined:
				delete(s.bookings, id) // the owner declined it: they are not going, nor is the assistant
			case !o.End.After(now):
			default:
				b.apply(o, now)
			}
		}
	}
	s.mu.Unlock()

	for _, id := range ask {
		s.mu.Lock()
		b := s.bookings[id]
		var series meetingwire.MeetingSeriesID
		if b != nil {
			series = b.Series
		}
		s.mu.Unlock()
		if b == nil {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		occ, err := p.Series(callCtx, series, now.Add(-calendarBack), now.Add(seriesHorizon))
		cancel()
		gone := errors.Is(err, meetingwire.ErrSeriesGone)
		if err != nil && !gone {
			s.logf("reading booking %s's series: %v", id, err)
			continue
		}
		s.mu.Lock()
		if s.bookings[id] != b {
			s.mu.Unlock()
			continue
		}
		b.SeriesRead = now
		if next, found := nextOccurrence(b, occ, now); found && !gone {
			b.apply(next, now)
		} else if gone || !slices.ContainsFunc(occ, func(o meetingwire.Occurrence) bool { return o.End.After(now) }) {
			// Deleted, left, or no occurrence ahead: the series is over for this booking.
			if b.Held.Join == "" {
				delete(s.bookings, id)
			} else {
				b.Repeat, b.Event = meetingwire.MeetingBookingRepeatOnce, b.Held.Event // it lives until its meeting ends
			}
			ends = append(ends, ending{b: *b, notice: "booking_series_ended"})
		}
		s.mu.Unlock()
	}
	return ends
}

// nextOccurrence is the first of a series' occurrences b may still join: not over, not handed over or skipped, not
// declined, not the one it holds.
func nextOccurrence(b *booking, occurrences []meetingwire.Occurrence, now time.Time) (meetingwire.Occurrence, bool) {
	var best meetingwire.Occurrence
	found := false
	for _, o := range occurrences {
		if b.done(o.Event) || o.Declined || !o.End.After(now) || (b.Held.Join != "" && b.Held.Event == o.Event) {
			continue
		}
		if !found || o.Start.Before(best.Start) {
			best, found = o, true
		}
	}
	return best, found
}

// handOver hands b's next meeting to p's join (its time came), unless a booked meeting of p that starts first and
// overlaps it still holds the assistant: then it is skipped, and the owner told. A series goes on to its next.
func (s *Service) handOver(ctx context.Context, p meetingwire.Provider, b *booking, now time.Time) (ending, bool) {
	s.mu.Lock()
	if s.bookings[b.ID] != b || !b.Next.known() {
		s.mu.Unlock()
		return ending{}, false
	}
	m := b.Next
	var candidates []booking
	for _, o := range s.bookings {
		h := o.Held
		if o.Provider != b.Provider || h.Join == "" || (o == b && h.Event == m.Event) || !h.overlaps(m) {
			continue
		}
		if h.Start.Before(m.Start) || (h.Start.Equal(m.Start) && (o == b || o.Created.Before(b.Created))) {
			candidates = append(candidates, *o)
		}
	}
	order := meetingwire.JoinOrder{Meeting: b.Meeting, Passcode: b.passcode, Event: m.Event, Title: b.Title,
		Organizer: b.Organizer, GiveUp: m.End, Background: true}
	s.mu.Unlock()
	slices.SortFunc(candidates, func(x, y booking) int { return x.Held.Start.Compare(y.Held.Start) })
	var winner *booking
	for i := range candidates {
		if p.Holds(candidates[i].Held.Join) {
			winner = &candidates[i]
			break
		}
	}
	if winner != nil {
		s.mu.Lock()
		e := ending{b: *b, notice: "booking_skipped_overlap", other: *winner}
		if s.bookings[b.ID] == b {
			s.passLocked(b, m, now)
		}
		s.mu.Unlock()
		s.logf("booking %s skipped a meeting that overlaps booking %s, which starts first", b.ID, winner.ID)
		return e, true
	}
	if order.Meeting == "" || !m.until().After(now) {
		s.mu.Lock()
		s.passLocked(b, m, now)
		s.mu.Unlock()
		return ending{}, false
	}
	s.logf("booking %s's meeting starts soon; handing it to the %s join", b.ID, p.ID())
	joinCtx := i18n.With(ctx, s.host.UserLang())
	j, err := p.Join(joinCtx, order)
	if err != nil {
		s.logf("booking %s: %v", b.ID, err) // the provider cannot join now: the next sweep sees why
		return ending{}, false
	}
	s.mu.Lock()
	if s.bookings[b.ID] == b {
		if j.JoinID != "" && (j.State == meetingwire.MeetingJoinStateJoined || j.State == meetingwire.MeetingJoinStateWaiting) {
			b.Held = m
			b.Held.Join = j.JoinID
		}
		s.passLocked(b, m, now)
	}
	s.mu.Unlock()
	return ending{}, false
}

// passLocked is b done with m (handed over or skipped; s.mu held): a series remembers it and reads its next one; a once
// booking that holds nothing ends.
func (s *Service) passLocked(b *booking, m bookedMeeting, now time.Time) {
	if b.series() {
		b.markDone(m, now)
		b.Next, b.Read = bookedMeeting{}, time.Time{}
		return
	}
	b.Next = bookedMeeting{}
	if b.Held.Join == "" {
		delete(s.bookings, b.ID)
	}
}

// tell tells the owner, on p's channel, that a booking ended or skipped a meeting on its own.
func (s *Service) tell(ctx context.Context, p meetingwire.Provider, e ending) {
	if e.notice == "" || p == nil {
		return
	}
	if owner, on := p.Owner(); !on || owner != e.b.Owner {
		return // another account is told nothing
	}
	lang := s.host.UserLang()
	args := i18n.Args{"meeting": meetingName(lang, e.b)}
	if e.other.ID != "" {
		args["other"] = meetingName(lang, e.other)
	}
	key := "meetings-" + e.notice + "-" + string(e.b.ID)
	if e.b.Next.known() {
		key += "-" + e.b.Next.Start.Format("0601021504")
	}
	if err := p.TellOwner(context.WithoutCancel(ctx), i18n.T(lang, "hub-meetings."+e.notice, args), key); err != nil {
		s.logf("telling the owner about booking %s: %v", e.b.ID, err)
	}
}

// meetingName is how a notice names b's meeting: its title, or (a private event, a typed meeting) its number as the
// owner reads it.
func meetingName(lang i18n.Lang, b booking) string {
	if t := strings.TrimSpace(b.Title); t != "" && !b.Private {
		return i18n.T(lang, "hub-meetings.meeting_titled", i18n.Args{"title": t})
	}
	return i18n.T(lang, "hub-meetings.meeting_number", i18n.Args{"number": b.Display})
}
