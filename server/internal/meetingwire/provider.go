package meetingwire

import (
	"context"
	"errors"
	"time"
)

// The provider seam (docs/architecture/core-and-modules.md "Provider seams"; docs/protocol/protocol.md "Meetings:
// joining and booking ahead"): the meetings layer (internal/meetings, in the extension manager) knows meetings,
// calendars, bookings and joins only through Provider. A module that brings a meeting service fills it through its
// botport seam; a build without such a module lists no provider, and the meetings routes answer
// meetings_off. What is a provider's own stays behind it: its join refusals and their words, its calendar
// authorization, the shape of its meeting numbers and links, what a passcode may be.

var (
	// ErrBadInput: what was given is not a meeting of this provider, or a passcode it does not take; 400
	// invalid_request.
	ErrBadInput = errors.New("not a meeting of this provider")
	// ErrNotFound: no such join, booking or calendar event; 404 not_found.
	ErrNotFound = errors.New("not found")
	// ErrOff: the provider cannot join meetings here now; 409 meetings_off.
	ErrOff = errors.New("joining meetings is off")
	// ErrGrantUnavailable: the calendar authorization is not offered here; 503 calendar_grant_unavailable.
	ErrGrantUnavailable = errors.New("the calendar authorization is not offered here")
	// ErrSeriesGone: a repeating event is no longer the owner's (deleted, or they left it).
	ErrSeriesGone = errors.New("the repeating event is no longer in the owner's calendar")
)

// MeetingSeriesID is a repeating calendar event, as its provider names it: what a series booking follows. Opaque
// outside its provider.
type MeetingSeriesID string

// Occurrence is one online meeting of a provider in the owner's calendar, as the provider read it: only timed,
// not cancelled occurrences the provider can join are given.
type Occurrence struct {
	Event MeetingEventID
	// Series is the repeating event it is an occurrence of; empty for one that does not repeat.
	Series MeetingSeriesID
	Title  string
	Start  time.Time
	End    time.Time
	// Meeting is the provider's own reference to the meeting (what its join takes); never logged whole. Display is how
	// the owner reads it.
	Meeting string
	Display string
	// IsOrganizer: the owner organizes it; OrganizerName otherwise names who does.
	IsOrganizer   bool
	OrganizerName string
	// Private: the event is private in the owner's calendar.
	Private bool
	// Declined: the owner declined this occurrence.
	Declined bool
}

// CalendarRead is a provider's calendar as read: its access, the open authorization's page while one is pending, and
// the occurrences when ready.
type CalendarRead struct {
	Access       MeetingCalendarAccess
	GrantPending bool
	GrantLink    string
	Occurrences  []Occurrence
}

// JoinOrder is one meeting the meetings layer sends the provider's assistant into.
type JoinOrder struct {
	// Meeting is the provider's reference (Occurrence.Meeting, or what ParseMeeting gave); Passcode as the owner gave it.
	Meeting  string
	Passcode string
	// Event, Title and Organizer say which calendar occurrence it is (none for a typed meeting); GiveUp is when a wait
	// for it to start ends (zero: the provider's own wait for a typed meeting).
	Event     MeetingEventID
	Title     string
	Organizer bool
	GiveUp    time.Time
	// Background: a booking's hand-over, with nobody looking at a page: the provider tells the owner itself, on its
	// own channel, when it fails.
	Background bool
}

// Provider is one meeting provider as the meetings layer asks of it. Every call answers ErrOff when the provider
// cannot join meetings here now.
type Provider interface {
	// ID names the provider: stable, lower-case, the label clients show for it.
	ID() MeetingProviderID
	// Owner is the provider's account the owner's bookings belong to, and on whether the provider can join meetings
	// here now. Off, or another account, drops the bookings; an empty account while on is one not known yet (they wait).
	Owner() (account string, on bool)

	// Calendar reads the owner's calendar from..to (under 40 days).
	Calendar(ctx context.Context, from, to time.Time) (CalendarRead, error)
	// Series reads the occurrences of a repeating event from..to (under 2 years): ErrSeriesGone when it is no longer
	// the owner's (deleted, or they left it).
	Series(ctx context.Context, series MeetingSeriesID, from, to time.Time) ([]Occurrence, error)
	// AskCalendarGrant starts (or joins) the owner's one-tap authorization of the calendar and gives its page.
	AskCalendarGrant(ctx context.Context) (string, error)

	// ParseMeeting reads a pasted link or typed number as one of the provider's meetings: its reference and how the
	// owner reads it; false when it is not one.
	ParseMeeting(input string) (meeting, display string, ok bool)
	// CheckPasscode refuses (ErrBadInput) a passcode the provider never takes.
	CheckPasscode(passcode string) error
	// Join sends the assistant into the meeting: joined, waiting (the provider tries until GiveUp) or failed, in the
	// language of ctx (i18n.From).
	Join(ctx context.Context, order JoinOrder) (MeetingJoin, error)
	// JoinStatus is where a join the provider follows is; false when it does not know it.
	JoinStatus(ctx context.Context, id MeetingJoinID) (MeetingJoin, bool)
	// StopJoin ends a wait the owner stopped (a booking cancelled or skipped); false when it was none.
	StopJoin(ctx context.Context, id MeetingJoinID) bool
	// Holds reports whether the assistant still waits for, or is in, the meeting of join id: an overlapping booked
	// meeting that starts later is then skipped.
	Holds(id MeetingJoinID) bool

	// TellOwner tells the owner text on the provider's own channel (its chat with them); key makes a repeat land once.
	TellOwner(ctx context.Context, text, key string) error
}
