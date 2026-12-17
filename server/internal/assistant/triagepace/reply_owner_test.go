package triagepace

import (
	"testing"
	"time"
)

// In a Lark group whose chatter keeps its grade by rule, a message the Lark plugin notes as quoting one of the owner's
// own messages ("（回复了我）" after its sender; the owner's own lines carry no id, so no "回复 <id>" note can point at
// them) is sorted at once inside the cooldown, as an @ of the owner is: in an ungrouped chat's context (no notes at
// all) and in one with the plugin's "(id=…)" notes. The same line without the note is still chatter kept by rule.
func TestAReplyToTheOwnersMessageIsSortedAtOnce(t *testing.T) {
	cases := []struct {
		name, line string
		asks       bool
	}{
		{"ungrouped chat, the note", "[12-14 09:05] Carol（回复了我）：yes, see above", true},
		{"notes, the note", "[12-14 09:05] Carol（回复了我）：yes, see above (id=om_9, 回复 om_2)", true},
		{"ungrouped chat, no note", "[12-14 09:05] Carol：yes, see above", false},
		{"notes, no note", "[12-14 09:05] Carol：yes, see above (id=om_9, 回复 om_2)", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock, model, b := newClock(), &fakeModel{}, &Book{}
			th := &thread{id: "item", kind: kindGroup, lark: larkGroup(), answer: tierFYI}
			sortedOnce(t, b, model, th, clock)
			th.move("[12-14 09:01] 我（自己说的，不归类）：I will look at the rollout", false)
			th.sorted = th.pos // the owner's own line came in sorted
			b.Sorted(th.id, th.context, clock.Now())
			clock.Advance(30 * time.Second) // well inside the cooldown
			th.move(tc.line, false)
			step := b.Triage(th.id, th.asMove(), owner, DefaultCooldown, clock.Now())
			switch {
			case tc.asks && (!step.Asks() || step.Why() != "reply"):
				t.Fatalf("step %+v, want asks (reply)", step)
			case !tc.asks && (!step.Keeps() || step.Why() != "group"):
				t.Fatalf("step %+v, want keeps (group)", step)
			}
			asked := pass(b, model, []*thread{th}, owner, DefaultCooldown, clock.Now())
			if want := map[bool]int{true: 2, false: 1}[tc.asks]; model.calls != want || len(asked) != want-1 {
				t.Fatalf("asked %v, %d call(s), want %d", asked, model.calls, want)
			}
		})
	}
}
