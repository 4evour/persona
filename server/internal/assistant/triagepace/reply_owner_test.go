package triagepace

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// replyToMe sets lark's reply_to_me_position to pos as the Lark plugin's lark block says it: the position of the
// newest unread message from someone else that quotes one of the owner's own messages.
func replyToMe(t *testing.T, lark *assistantwire.InboxLark, pos string) {
	t.Helper()
	if err := json.Unmarshal([]byte(`{"reply_to_me_position":"`+pos+`"}`), lark); err != nil {
		t.Fatal(err)
	}
}

// In a Lark group whose chatter keeps its grade by rule, a message the Lark plugin names as quoting one of the owner's
// own messages (reply_to_me_position; the context is plain text, the owner's own lines carry no id) is sorted at once
// inside the cooldown, as an @ of the owner is. Once a committed sort covered that position, the chatter after it
// keeps its grade by rule again; a newer reply is sorted at once again, and so is one the Book holds nothing about (the
// hub restarted). A sender's name that reads like a note says nothing.
func TestALarkReplyToTheOwnersMessageIsSortedAtOnce(t *testing.T) {
	step := func(b *Book, th *thread, clock *fakeClock) Step {
		return b.Triage(th.id, th.asMove(), owner, DefaultCooldown, clock.Now())
	}
	t.Run("named by the plugin, then covered", func(t *testing.T) {
		clock, model, b := newClock(), &fakeModel{}, &Book{}
		th := &thread{id: "item", kind: kindGroup, lark: larkGroup(), answer: tierFYI}
		sortedOnce(t, b, model, th, clock)
		clock.Advance(30 * time.Second) // well inside the cooldown
		th.move("[12-14 09:05] Team: Alice：yes, see above", false)
		replyToMe(t, th.lark, th.last())
		if s := step(b, th, clock); !s.Asks() || s.Why() != "reply" {
			t.Fatalf("the reply to the owner's message: step %+v, want asks (reply)", s)
		}
		if asked := pass(b, model, []*thread{th}, owner, DefaultCooldown, clock.Now()); len(asked) != 1 || model.calls != 2 {
			t.Fatalf("the reply to the owner's message: asked %v, %d call(s), want sorted", asked, model.calls)
		}

		clock.Advance(30 * time.Second)
		th.move("[12-14 09:06] Bob：lunch?", false) // the item keeps the reply's position while it is open
		if s := step(b, th, clock); !s.Keeps() || s.Why() != "group" {
			t.Fatalf("chatter after the sorted reply: step %+v, want keeps (group)", s)
		}
		pass(b, model, []*thread{th}, owner, DefaultCooldown, clock.Now())

		clock.Advance(30 * time.Second)
		th.move("[12-14 09:07] Carol：and the other one?", false)
		replyToMe(t, th.lark, th.last())
		if s := step(b, th, clock); !s.Asks() || s.Why() != "reply" {
			t.Fatalf("a newer reply to the owner's message: step %+v, want asks (reply)", s)
		}
	})
	t.Run("a kept step covers it too", func(t *testing.T) {
		clock, model, b := newClock(), &fakeModel{}, &Book{}
		th := &thread{id: "item", kind: kindGroup, lark: larkGroup(), answer: tierFYI}
		th.move("[12-14 09:00] Carol：yes, see above", false)
		replyToMe(t, th.lark, th.last())
		pass(b, model, []*thread{th}, owner, DefaultCooldown, clock.Now()) // the first sort was shown it
		for i, line := range []string{"[12-14 09:01] Bob：ok", "[12-14 09:02] Bob：lunch?"} {
			clock.Advance(30 * time.Second)
			th.move(line, false)
			if s := step(b, th, clock); !s.Keeps() || s.Why() != "group" {
				t.Fatalf("chatter %d after the first sort: step %+v, want keeps (group)", i, s)
			}
			pass(b, model, []*thread{th}, owner, DefaultCooldown, clock.Now())
		}
		if model.calls != 1 {
			t.Fatalf("%d call(s), want 1 (the first sort)", model.calls)
		}
	})
	t.Run("the hub restarted", func(t *testing.T) {
		clock, model, b := newClock(), &fakeModel{}, &Book{}
		th := &thread{id: "item", kind: kindGroup, lark: larkGroup(), answer: tierFYI}
		sortedOnce(t, b, model, th, clock)
		th.move("[12-14 09:05] Carol：yes, see above", false)
		replyToMe(t, th.lark, th.last())
		pass(b, model, []*thread{th}, owner, DefaultCooldown, clock.Now())
		b.Forget(th.id) // what a restarted hub holds of it: nothing
		clock.Advance(30 * time.Second)
		th.move("[12-14 09:06] Bob：lunch?", false)
		if s := step(b, th, clock); !s.Asks() || s.Why() != "reply" {
			t.Fatalf("a reply the Book holds nothing about: step %+v, want asks (reply)", s)
		}
	})
	t.Run("a name that reads like a note", func(t *testing.T) {
		for _, line := range []string{
			"[12-14 09:05] 乙（回复了我）：午饭吃什么",     // i18n-ignore: a sender's name as the plugin writes it
			"[12-14 09:05] 小王（回复了我）备忘号：午饭吃什么", // i18n-ignore: a sender's name as the plugin writes it
		} {
			clock, model, b := newClock(), &fakeModel{}, &Book{}
			th := &thread{id: "item", kind: kindGroup, lark: larkGroup(), answer: tierFYI}
			sortedOnce(t, b, model, th, clock)
			clock.Advance(30 * time.Second)
			th.move(line, false)
			if s := step(b, th, clock); !s.Keeps() || s.Why() != "group" {
				t.Fatalf("%q with no reply_to_me_position: step %+v, want keeps (group)", line, s)
			}
		}
	})
}
