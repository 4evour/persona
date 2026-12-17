package integration_test

import (
	"strconv"
	"testing"
	"time"
)

// newTok is a token for one test message, so the model's calls say which messages they showed.
func newTok() string { return "#k" + strconv.FormatInt(token.Add(1), 10) }

// Through the Inbox, a Lark group's message that quotes one of the owner's own messages is sorted at once inside the
// cooldown, though the group's chatter keeps its grade by rule: the Lark plugin writes the owner's messages with no id,
// so it says so itself with "（回复了我）" after the sender. This holds in an ungrouped chat's context (no notes at all)
// and in one with the plugin's "(id=…)" notes, where a reply to that message is sorted at once too. The same messages
// without the note keep their grade by rule with no model call, and the item's history shows the sender's own name.
func TestALarkGroupsReplyToTheOwnersMessageIsSortedAtOnce(t *testing.T) {
	t.Run("ungrouped_chat_without_notes", func(t *testing.T) {
		e := newEnv(t, nil)
		marked := e.larkChat("reply_marked", "group", true)
		plain := e.larkChat("reply_plain", "group", true)
		for _, c := range []*convo{marked, plain} {
			tok := newTok()
			sayAsIs(c, e.clock.Now(), "李四", "大家好 "+tok, "["+e.clock.Now().Format("01-02 15:04")+"] 李四：大家好 "+tok, false)
		}
		e.round()
		if n, _ := e.model.counts(); n != 2 {
			t.Fatalf("first sort: %d call(s), want 2", n)
		}

		e.clock.Advance(time.Minute)
		at := "[" + e.clock.Now().Format("01-02 15:04") + "] "
		markedTok, plainTok := newTok(), newTok()
		sayAsIs(marked, e.clock.Now(), "张三", "好的，我下午看 "+markedTok, at+"张三（回复了我）：好的，我下午看 "+markedTok, false)
		sayAsIs(plain, e.clock.Now(), "张三", "好的，我下午看 "+plainTok, at+"张三：好的，我下午看 "+plainTok, false)
		before, _ := e.model.counts()
		e.round()
		after, _ := e.model.counts()
		if after != before+1 {
			t.Errorf("a reply to the owner's message and plain chatter, inside the cooldown: %d call(s), want 1", after-before)
		}
		if _, ok := e.model.seenAt(markedTok); !ok {
			t.Errorf("the reply to the owner's message was not shown to the model: kept by rule")
		}
		if _, ok := e.model.seenAt(plainTok); ok {
			t.Errorf("plain chatter was shown to the model: want its grade kept by rule")
		}
		for _, c := range []*convo{marked, plain} {
			if row := e.item(c); row.TriagedAt != row.Last || row.Tier != "fyi" {
				t.Errorf("%s: tier %q triaged_at %q last %q (want sorted at its newest message)", c.thread, row.Tier, row.TriagedAt, row.Last)
			}
		}
		row := e.item(marked)
		var senders []string
		for _, entry := range row.Chain {
			for _, m := range entry.Messages {
				senders = append(senders, m.Sender)
			}
		}
		if len(senders) == 0 || senders[len(senders)-1] != "张三" {
			t.Errorf("history senders %q: want the newest one shown as 张三, without the plugin's note", senders)
		}
	})

	t.Run("chat_with_id_notes_and_a_reply_chain", func(t *testing.T) {
		e := newEnv(t, nil)
		marked := e.larkChat("chain_marked", "group", true)
		plain := e.larkChat("chain_plain", "group", true)
		for _, c := range []*convo{marked, plain} {
			tok := newTok()
			sayAsIs(c, e.clock.Now(), "李四", "大家好 "+tok,
				"["+e.clock.Now().Format("01-02 15:04")+"] 李四：大家好 "+tok+" (id="+c.feed+"-1)", false)
		}
		e.round()
		if n, _ := e.model.counts(); n != 2 {
			t.Fatalf("first sort: %d call(s), want 2", n)
		}

		say := func(sender, note, text, id, replyTo string) string {
			tok := newTok()
			for _, c := range []*convo{marked, plain} {
				from := sender
				if c == marked {
					from += note
				}
				sayAsIs(c, e.clock.Now(), sender, text+" "+tok, "["+e.clock.Now().Format("01-02 15:04")+"] "+from+"："+text+" "+tok+
					" (id="+c.feed+"-"+id+", 回复 "+c.feed+"-"+replyTo+")", false)
			}
			return tok
		}
		e.clock.Advance(time.Minute)
		say("张三", "（回复了我）", "收到", "2", "owner") // quotes the owner's message, which carries no id
		before, _ := e.model.counts()
		e.round()
		if after, _ := e.model.counts(); after != before+1 {
			t.Errorf("a reply to the owner's message, inside the cooldown: %d call(s), want 1 (the marked chat's)", after-before)
		}

		e.clock.Advance(time.Minute)
		say("王五", "", "我也同意", "3", "2") // replies to that reply
		before, _ = e.model.counts()
		e.round()
		if after, _ := e.model.counts(); after != before+1 {
			t.Errorf("a reply to the reply, inside the cooldown: %d call(s), want 1 (the marked chat's)", after-before)
		}
		for _, c := range []*convo{marked, plain} {
			if row := e.item(c); row.TriagedAt != row.Last {
				t.Errorf("%s: triaged_at %q last %q (want sorted at its newest message)", c.thread, row.TriagedAt, row.Last)
			}
		}
	})
}
