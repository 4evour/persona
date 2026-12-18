package assistant

import (
	"context"
	"slices"

	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/kb"
)

// Conversations that write to other people (docs/assistant/knowledge.md "Who reads the private parts"). The inbox's
// AI twin drafts and sends replies to the people who wrote, Lark /agent answers in chats other people read, and a
// conversation an extension opens hands its answers to that extension, which may send them anywhere. None of them
// reads the private parts of a person's profile: the user's own words about someone, and the guesses about them
// (kb.PrivateProfileLine). The hub drops those lines from everything its tools give such a conversation, whatever the
// tool (kb_get and kb_search, and conversation_read, agent_read or any other that could quote them), and kb_search
// passes over them so they do not take up its limit. The heading of a profile asking the model not to pass it on stays,
// but it is no longer what keeps them out.
//
// When it cannot be told where a conversation comes from, it is taken for one of these: reading a little less is the
// smaller harm. That is the case while the origins cannot be read, and for a conversation not noted yet while a start
// on its machine is under way (its first tool calls can come before its origin is noted).

// outwardOrigins are the origins of conversations that write to other people (as attendeeNeverOrigins, but for the
// channels: a channel conversation is the user's own, with the user, in a private chat).
var outwardOrigins = []string{OriginInbox, OriginLarkAgent, OriginExtension, OriginMeeting}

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
	return !known || outwardOrigin(o) || o == nil && s.assistantStarting(machine) || s.visitor(ctx, machine, session)
}

// visitor says whether conversation or Agent session on machine is a visitor's (larkxdm/visitor.go), from where it came,
// however far back: a private-DM visitor's full session (larkx's book) or guest, one noted a visitor's (convOrigin.DM,
// one of theirs opened or scheduled), a conversation conversation_new opened from one of these, and an Agent one of
// these started (its custody, its to-do's origin). It reads like those above, and fails closed: so is one while a book
// cannot be read, and one nothing tells the origin of while a visitor's start is under way on its machine.
func (s *Service) visitor(ctx context.Context, machine, session string) bool {
	next, seen := [][2]string{{machine, session}}, map[string]bool{}
	for ; len(next) > 0 && len(seen) < 8*custodyDepth; next = next[1:] {
		m, id := s.canonical(next[0][0]), next[0][1]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		o, known := s.originOf(ctx, id)
		_, guest, err := larkxDMGuestOf(s, ctx, m, id)
		full, ferr := larkxComponent(s).FullSession(ctx, id)
		if !known || guest || full || err != nil || ferr != nil || o != nil && o.DM {
			return true
		}
		from := len(next)
		if o != nil && o.Origin == OriginSpawned {
			next = append(next, [2]string{o.MachineID, o.Ref})
		} else if o == nil { // an Agent (or a conversation not noted yet): what started it
			for _, r := range s.custodyRows(ctx, m, id) {
				next = append(next, [2]string{r.ParentMachine, r.ParentSession})
			}
			if t, ok := s.taskOf(ctx, m, id); ok {
				next = append(next, [2]string{"", t.Origin})
			}
		}
		if s.startingAssistants.Visitor(m, id, o == nil && len(next) == from) {
			return true
		}
	}
	return len(next) > 0 // too far back to tell
}

// visitorTodo says whether what a call hands an Agent for to-do id is a visitor's: the call's (requestrole.Visitor), or
// the to-do's, made by a visitor's conversation.
func (s *Service) visitorTodo(ctx context.Context, id any) bool {
	name, _ := id.(string)
	t, ok := s.todoNow(name)
	return requestrole.Visitor(ctx) || ok && s.visitor(ctx, "", t.Origin)
}

// outwardOrigin says whether o is the origin of a conversation that writes to other people: one of outwardOrigins, or
// one an extension opened.
func outwardOrigin(o *convOrigin) bool {
	return o != nil && (slices.Contains(outwardOrigins, o.Origin) || o.Ext != "")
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

// assistantStarting says whether a conversation is being started on machine (beginAssistantStart).
func (s *Service) assistantStarting(machine string) bool {
	if machine == "" {
		return false
	}
	if s.devs != nil {
		machine = s.devs.Canonical(machine)
	}
	return s.startingAssistants.Active(machine)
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
