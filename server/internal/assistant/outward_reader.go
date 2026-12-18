package assistant

import (
	"context"
	"slices"

	"github.com/nwverse/persona/server/internal/assistant/larkxdm"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/kb"
)

// Conversations that write to other people (the Inbox's AI twin, Lark /agent, one an extension opened) and a private-DM
// visitor's read none of the private parts of a person's profile (kb.PrivateProfileLine), whatever the tool gives them
// (docs/assistant/knowledge.md "Who reads the private parts"). When it cannot be told where a conversation comes from
// (the origins cannot be read; not noted yet while a start on its machine is under way), it is taken for one of them.

// outwardReader says whether conversation session on machine writes to other people, so reads no private part of a
// profile. A call that names no conversation (the hub's own, or an Agent's) is not one.
func (s *Service) outwardReader(ctx context.Context, machine, session string) bool {
	if session == "" {
		return false
	}
	if _, pending := s.pendingPageRoutineStartBound(machine, session); pending && !s.visitor(ctx, machine, session) {
		// The hub created this exact page-routine start. Its origin is task-internal even before originSet can record it.
		return false
	}
	o, known := s.originOf(ctx, session)
	return !known || outwardOrigin(o) || o == nil && s.startingAssistants.Active(s.canonical(machine)) || s.visitor(ctx, machine, session)
}

// visitor says whether conversation or Agent session on machine is a visitor's (larkxdm.VisitorOf): a private-DM
// visitor's full session or guest, one noted a visitor's (convOrigin.DM), what conversation_new opened from one, or an
// Agent one started (its custody, its to-do's origin); also while a book cannot be read.
func (s *Service) visitor(ctx context.Context, machine, session string) bool {
	return larkxdm.VisitorOf(machine, session, func(m, id string) (st larkxdm.VisitorStep) {
		m = s.canonical(m)
		o, known := s.originOf(ctx, id)
		_, guest, err := larkxDMGuestOf(s, ctx, m, id)
		full, ferr := larkxComponent(s).FullSession(ctx, id)
		st.Visitor, st.Untold = !known || guest || full || err != nil || ferr != nil || o != nil && o.DM, o == nil
		if o != nil && o.Origin == OriginSpawned {
			st.From = append(st.From, [2]string{o.MachineID, o.Ref})
		} else if o == nil { // an Agent: what started it
			for _, r := range s.custodyRows(ctx, m, id) {
				st.From = append(st.From, [2]string{r.ParentMachine, r.ParentSession})
			}
			if t, ok := s.taskOf(ctx, m, id); ok {
				st.From = append(st.From, [2]string{"", t.Origin})
			}
		}
		return st
	}, func(m, id string, untold bool) bool { return s.startingAssistants.Visitor(s.canonical(m), id, untold) })
}

// visitorTodo says whether what a call hands an Agent for to-do id is a visitor's: the call's, or the to-do's origin's.
func (s *Service) visitorTodo(ctx context.Context, id any) bool {
	name, _ := id.(string)
	t, ok := s.todoNow(name)
	return requestrole.Visitor(ctx) || ok && s.visitor(ctx, "", t.Origin)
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
// or, noted before that, a visitor's full session in larkx's book. known is false while the origins cannot be read;
// the hub's own call is the owner's.
func (s *Service) notOwnerSession(ctx context.Context, machine, session string) (notOwner, known bool) {
	o, known := s.originOf(ctx, session)
	if visitor, starting := s.pageRoutine().StartingVisitor(ctx, machine, session); starting && o == nil {
		o = &convOrigin{Origin: OriginTask, Visitor: visitor}
	}
	return o != nil && o.Visitor || isOutwardReader(ctx) || outwardOrigin(o) || s.visitor(ctx, machine, session), known || session == ""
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
