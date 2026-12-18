package assistant

import (
	"cmp"
	"context"
	"slices"

	"github.com/nwverse/persona/server/internal/assistant/larkxdm"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/kb"
)

// outwardReader says whether conversation session on machine writes to other people (the Inbox's AI twin, Lark /agent,
// one an extension opened) or is a private-DM visitor's, so reads none of the private parts of a person's profile
// (kb.PrivateProfileLine) whatever the tool gives it (docs/assistant/knowledge.md "Who reads the private parts"); so
// does one whose origin cannot be told (the origins cannot be read; not noted yet while a start on its machine is under
// way). A call that names no conversation (the hub's own, or an Agent's) is not one.
func (s *Service) outwardReader(ctx context.Context, machine, session string) bool {
	if session == "" {
		return false
	}
	if _, pending := s.pendingPageRoutineStartBound(machine, session); pending && s.visitor(ctx, machine, session) == "" {
		// The hub created this exact page-routine start. Its origin is task-internal even before originSet can record it.
		return false
	}
	o, known := s.originOf(ctx, session)
	return !known || outwardOrigin(o) || o == nil && s.startingAssistants.Active(s.canonical(machine)) || s.visitor(ctx, machine, session) != ""
}

// visitor is whose visitor's tree conversation or Agent session is, as its own record (a guest; convOrigin.DM; larkx's
// books) or what it came from says (larkxdm.VisitorOf); larkxdm.Unsure when that cannot be told, "" for the owner's.
func (s *Service) visitor(ctx context.Context, machine, session string) string {
	return larkxdm.VisitorOf(ctx, s.canonical(machine), session, func(m, id string) (root string, unknown bool, from [][2]string, untold bool) {
		o, known := s.originOf(ctx, id)
		_, guest, err := larkxDMGuestOf(s, ctx, m, id)
		if root = cmp.Or(o, &convOrigin{}).DM; guest {
			root = id
		}
		unknown, untold = !known || err != nil, known && (o == nil || o.By == originByBackfill) // a backfill's is a guess
		if o != nil && o.Origin == OriginSpawned {
			from = append(from, [2]string{s.canonical(o.MachineID), o.Ref})
		} else if o == nil { // an Agent: what started it
			for _, r := range s.custodyRows(ctx, m, id) {
				from = append(from, [2]string{s.canonical(r.ParentMachine), r.ParentSession})
			}
			if t, ok := s.taskOf(ctx, m, id); ok {
				from = append(from, [2]string{"", t.Origin})
			}
		}
		return root, unknown, from, untold
	}, larkxComponent(s).VisitorKept)
}

// visitorTodo is whose visitor's tree what a call hands an Agent for to-do id is: the call's, or the to-do's origin's.
func (s *Service) visitorTodo(ctx context.Context, id any) string {
	name, _ := id.(string)
	t, _ := s.todoNow(name)
	return cmp.Or(requestrole.Visitor(ctx), s.visitor(ctx, "", t.Origin))
}

// outwardOrigin says whether o is the origin of a conversation that writes to other people: the Inbox's, Lark /agent's,
// an extension's or a meeting's (as attendeeNeverOrigins, but a channel's is the user's own private chat), or one an
// extension opened.
func outwardOrigin(o *convOrigin) bool {
	return o != nil && (slices.Contains([]string{OriginInbox, OriginLarkAgent, OriginExtension, OriginMeeting}, o.Origin) || o.Ext != "")
}

// notOwnerSession says whether conversation session is not the owner's, so neither is what it opens or schedules
// (requestrole.NotOwner): one that writes to other people (outwardOrigin, or the call's mark: also one whose start has
// not noted its origin yet), one noted someone else's (convOrigin.Visitor; a routine's run not noted yet is its task's)
// or a visitor's (visitor). known is false while the origins cannot be read or whose it is cannot be told
// (larkxdm.Unsure: what it opens or schedules could not be noted); the hub's own call is the owner's.
func (s *Service) notOwnerSession(ctx context.Context, machine, session string) (notOwner, known bool) {
	o, known := s.originOf(ctx, session)
	if visitor, starting := s.pageRoutine().StartingVisitor(ctx, machine, session); starting && o == nil {
		o = &convOrigin{Origin: OriginTask, Visitor: visitor}
	}
	return o != nil && o.Visitor || isOutwardReader(ctx) || outwardOrigin(o) || s.visitor(ctx, machine, session) != "", (known || session == "") && s.visitor(ctx, machine, session) != larkxdm.Unsure
}

// withOutwardReader marks the context of a tool call from such a conversation (Tool); isOutwardReader reads the mark.
var withOutwardReader, isOutwardReader = requestrole.WithOutward, requestrole.Outward

// outwardText is text as a tool gives it to the conversation: without the private parts of profiles when outward.
func outwardText(outward bool, text string) string {
	if !outward {
		return text
	}
	return kb.WithoutPrivateProfile(text)
}
