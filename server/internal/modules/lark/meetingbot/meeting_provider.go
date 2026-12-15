package meetingbot

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/larkmeetingwire"
	"github.com/nwverse/persona/server/internal/meetingwire"
)

// The Feishu meeting provider (docs/protocol/protocol.md "Meetings: joining and booking ahead"): the meetings layer
// (internal/meetings) reaches the bot's meetings and the owner's Feishu calendar only through meetingwire.Provider,
// which this fills over the join the owner's pick uses (joinPicked: its waits, refusals, passwords and the failure
// told in the bot's chat) and the calendar reads (the calendar view, and a series' instances). What is Feishu's stays
// here: bots/join's codes and their words, the calendar grant, the 9-digit meeting number and its links, the password.

// FeishuProvider is the provider's id.
const FeishuProvider meetingwire.MeetingProviderID = "feishu"

// MeetingProvider is the service as a meeting provider (botport.MeetingService).
func (s *Service) MeetingProvider() meetingwire.Provider {
	if s == nil || s.host == nil {
		return nil
	}
	return feishuProvider{s: s}
}

type feishuProvider struct{ s *Service }

var _ meetingwire.Provider = feishuProvider{}

func (p feishuProvider) ID() meetingwire.MeetingProviderID { return FeishuProvider }

// Owner is the paired owner's open id while the bot can join meetings here (on false: it cannot, and the bookings go;
// an empty owner while on is one not known yet).
func (p feishuProvider) Owner() (string, bool) {
	if !p.s.joinsOn() {
		return "", false
	}
	return p.s.currentOwner(), true
}

// Calendar reads the owner's Feishu calendar view from..to.
func (p feishuProvider) Calendar(ctx context.Context, from, to time.Time) (meetingwire.CalendarRead, error) {
	acc, none, ready, err := p.s.calendarAccess(ctx)
	if errors.Is(err, larkmeetingwire.ErrJoinOff) {
		return meetingwire.CalendarRead{}, meetingwire.ErrOff
	}
	if err != nil {
		return meetingwire.CalendarRead{}, err
	}
	if !ready {
		return calendarState(none), nil
	}
	meetings, err := p.s.readOwnerCalendar(ctx, &acc, from, to)
	if errors.Is(err, errCalendarScope) {
		return calendarState(p.s.needsGrant(ctx, acc.grants)), nil
	}
	if err != nil {
		return meetingwire.CalendarRead{}, err
	}
	out := meetingwire.CalendarRead{Access: meetingwire.MeetingCalendarAccessReady, Occurrences: occurrences(meetings)}
	// A pick of the legacy route (JoinByNumber's event_id) finds these too.
	events := make(map[larkmeetingwire.LarkCalendarEventID]larkmeetingwire.CalendarMeeting, len(meetings))
	for _, m := range meetings {
		events[m.Event] = m
	}
	p.s.joins.mu.Lock()
	p.s.joins.forOwnerLocked(acc.owner)
	if len(events) <= maxCachedEvents {
		p.s.joins.events = events
	}
	p.s.joins.mu.Unlock()
	return out, nil
}

// maxCachedEvents is the most calendar events kept for the legacy route's picks.
const maxCachedEvents = 1000

// calendarState is the legacy upcoming answer that says why the calendar cannot be read, as a provider's read.
func calendarState(up larkmeetingwire.LarkUpcomingMeetings) meetingwire.CalendarRead {
	access := meetingwire.MeetingCalendarAccessUnavailable
	if up.Calendar == larkmeetingwire.LarkCalendarAccessNeedsGrant {
		access = meetingwire.MeetingCalendarAccessNeedsGrant
	}
	return meetingwire.CalendarRead{Access: access, GrantPending: up.GrantPending, GrantLink: up.GrantLink}
}

// occurrences are the Feishu video meetings among meetings, with their numbers.
func occurrences(meetings []larkmeetingwire.CalendarMeeting) []meetingwire.Occurrence {
	out := make([]meetingwire.Occurrence, 0, len(meetings))
	for _, m := range meetings {
		if !m.FeishuVideo {
			continue
		}
		// The number is the meeting link's last 9 digits (unverified against a live calendar: MeetingNoFromURL).
		no, ok := larkmeetingwire.MeetingNoFromURL(m.MeetingURL)
		if !ok {
			continue
		}
		o := meetingwire.Occurrence{Event: meetingwire.MeetingEventID(m.Event), Series: meetingwire.MeetingSeriesID(m.Series),
			Title: m.Title, Start: m.Start, End: m.End, Meeting: no, Display: groupDigits(no), IsOrganizer: m.OwnOrganized,
			Private: m.Private, Declined: m.Declined}
		if !m.OwnOrganized {
			o.OrganizerName = m.OrganizerName
		}
		out = append(out, o)
	}
	return out
}

// groupDigits is a meeting number as Feishu writes it: digits in threes.
func groupDigits(no string) string {
	var b strings.Builder
	for i, r := range no {
		if i > 0 && i%3 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Series reads a repeating event's occurrences from..to (its instances). meetingwire.ErrSeriesGone: Feishu says it is
// not found (193001), not the owner's to read (193002: they left it) or deleted (193003).
func (p feishuProvider) Series(ctx context.Context, series meetingwire.MeetingSeriesID, from, to time.Time) ([]meetingwire.Occurrence, error) {
	acc, _, ready, err := p.s.calendarAccess(ctx)
	if errors.Is(err, larkmeetingwire.ErrJoinOff) {
		return nil, meetingwire.ErrOff
	}
	if err != nil {
		return nil, err
	}
	if !ready {
		return nil, errCalendarScope
	}
	var meetings []larkmeetingwire.CalendarMeeting
	err = acc.readAs(ctx, func(token string) error {
		calendar, cerr := p.s.primaryCalendar(ctx, acc.cc, acc.owner, token)
		if cerr != nil {
			return cerr
		}
		callCtx, cancel := context.WithTimeout(ctx, meetingCallTimeout)
		defer cancel()
		var rerr error
		meetings, rerr = acc.cc.CalendarSeriesAsUser(callCtx, token, calendar, larkmeetingwire.LarkCalendarSeriesID(series), from, to)
		return rerr
	})
	if err != nil {
		switch botcard.ErrorCode(err) {
		case 193001, 193002, 193003:
			return nil, meetingwire.ErrSeriesGone
		}
		return nil, err
	}
	return occurrences(meetings), nil
}

// AskCalendarGrant starts (or joins) the owner's one-tap authorization of their calendar.
func (p feishuProvider) AskCalendarGrant(ctx context.Context) (string, error) {
	out, err := p.s.AskCalendarGrant(ctx)
	switch {
	case errors.Is(err, larkmeetingwire.ErrJoinOff):
		return "", meetingwire.ErrOff
	case errors.Is(err, larkmeetingwire.ErrCalendarGrantUnavailable):
		return "", meetingwire.ErrGrantUnavailable
	case err != nil:
		return "", err
	}
	return out.Link, nil
}

// ParseMeeting reads a 9-digit meeting number (spaces or dashes allowed) or a Feishu / Lark meeting link.
func (p feishuProvider) ParseMeeting(input string) (string, string, bool) {
	no, ok := larkmeetingwire.ParseMeetingNo(input)
	if !ok {
		return "", "", false
	}
	return no, groupDigits(no), true
}

// CheckPasscode refuses a password longer than Feishu takes.
func (p feishuProvider) CheckPasscode(passcode string) error {
	if len([]rune(strings.TrimSpace(passcode))) > maxPasswordLen {
		return meetingwire.ErrBadInput
	}
	return nil
}

// Join joins the meeting as the owner's pick does: at once, or a wait until order.GiveUp (2 hours for a typed number).
// A background join that fails is told to the owner in the bot's chat.
func (p feishuProvider) Join(ctx context.Context, order meetingwire.JoinOrder) (meetingwire.MeetingJoin, error) {
	s := p.s
	if !s.joinsOn() {
		return meetingwire.MeetingJoin{}, meetingwire.ErrOff
	}
	no, ok := larkmeetingwire.ParseMeetingNo(order.Meeting)
	if !ok {
		return meetingwire.MeetingJoin{}, meetingwire.ErrBadInput
	}
	password := strings.TrimSpace(order.Passcode)
	if p.CheckPasscode(password) != nil {
		return meetingwire.MeetingJoin{}, meetingwire.ErrBadInput
	}
	owner := s.currentOwner()
	if owner == "" {
		return meetingwire.MeetingJoin{}, meetingwire.ErrOff
	}
	s.loadWaiting(ctx)
	era := s.joinEra()
	lang := s.lang(ctx)
	giveUp := order.GiveUp
	if now := s.clock().UTC(); !giveUp.After(now) {
		giveUp = now.Add(typedNumberWait)
	}
	ans, err := s.joinPicked(ctx, owner, era, lang, pickSpec{meetingNo: no, password: password,
		event: larkmeetingwire.LarkCalendarEventID(order.Event), title: order.Title, organizer: order.Organizer, giveUp: giveUp})
	if errors.Is(err, larkmeetingwire.ErrJoinOff) {
		return meetingwire.MeetingJoin{}, meetingwire.ErrOff
	}
	if err != nil {
		return meetingwire.MeetingJoin{}, err
	}
	if order.Background && ans.State == larkmeetingwire.LarkMeetingJoinStateFailed {
		// Nobody is looking at a page: the owner is told as a wait's failure is.
		s.tellOwnerJoinFailed(context.WithoutCancel(ctx), &keptJoin{Recording: newJoinRecordingID(), MeetingNo: no,
			Title: order.Title, Organizer: order.Organizer, Owner: owner}, ans.Reason)
	}
	return meetingJoin(ans), nil
}

// meetingJoin is the legacy answer as the meetings layer's: the join id is the recording id.
func meetingJoin(j larkmeetingwire.LarkMeetingJoin) meetingwire.MeetingJoin {
	out := meetingwire.MeetingJoin{Provider: FeishuProvider, JoinID: meetingwire.MeetingJoinID(j.RecordingID),
		State: meetingwire.MeetingJoinState(j.State), Reason: string(j.Reason), Message: j.Message, GiveUpAt: j.GiveUpAt,
		Retryable: j.Retryable, Action: meetingwire.MeetingJoinActionNone}
	if j.State == larkmeetingwire.LarkMeetingJoinStateJoined {
		out.RecordingID = string(j.RecordingID)
	}
	switch j.Action {
	case larkmeetingwire.LarkMeetingJoinActionPassword:
		out.Action = meetingwire.MeetingJoinActionPasscode
	case larkmeetingwire.LarkMeetingJoinActionEnablePermissions:
		out.Action = meetingwire.MeetingJoinActionProviderSettings
	}
	return out
}

// JoinStatus is where a join (a recording id) is.
func (p feishuProvider) JoinStatus(ctx context.Context, id meetingwire.MeetingJoinID) (meetingwire.MeetingJoin, bool) {
	j, ok := p.s.JoinStatus(ctx, larkmeetingwire.LarkJoinRecordingID(id))
	if !ok {
		return meetingwire.MeetingJoin{}, false
	}
	return meetingJoin(j), true
}

// StopJoin ends the wait id names.
func (p feishuProvider) StopJoin(ctx context.Context, id meetingwire.MeetingJoinID) bool {
	return p.s.stopWaitingJoin(ctx, string(id))
}

// Holds reports whether the bot still waits for, or is in, the meeting of join id.
func (p feishuProvider) Holds(id meetingwire.MeetingJoinID) bool {
	if id == "" {
		return false
	}
	p.s.joins.mu.Lock()
	waiting := p.s.joins.waiting[larkmeetingwire.LarkJoinRecordingID(id)] != nil
	p.s.joins.mu.Unlock()
	return waiting || p.s.sessionByRecordingID(string(id)) != nil
}

// TellOwner tells the paired owner text in the bot's chat.
func (p feishuProvider) TellOwner(ctx context.Context, text, key string) error {
	client, owner, _, _, ok := p.s.host.BotClient()
	if !ok || client == nil || owner == "" {
		return meetingwire.ErrOff
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), meetingCallTimeout)
	defer cancel()
	_, _, err := client.SendUser(sendCtx, owner, botcard.TypeText, botcard.TextContent(text), key[:min(len(key), 50)])
	return err
}
