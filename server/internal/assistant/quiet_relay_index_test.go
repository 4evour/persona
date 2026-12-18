package assistant

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/db"
)

// Quiet relays folded into one event list every relay, not a cut of the first one, and the folded block stays within
// the FYI budget while expand_event still has every relay in full (#34743).
func TestQuietRelayFoldListsEveryRelay(t *testing.T) {
	ctx := t.Context()
	d, err := db.Open(ctx, newMigratedDatabase(t, db.ManagerSet), db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	s, _ := newQuietServiceOn(t, d)
	const machine, session = "server", "conv1"
	at := time.Now().Add(-time.Hour)
	titles := []string{"Release lead", "Infra duty", "Test line", "Legacy cleanup", "Search ranking"}
	var queued []relayMsg
	for i, title := range titles {
		queued = append(queued, relayMsg{From: fmt.Sprintf("conv-%d", i), FromTitle: title, Tool: "conversation_send",
			Text: fmt.Sprintf("Ask %d: update the goal page.\n", i) + strings.Repeat("背景细节。", 60) + fmt.Sprintf("\nEnd of relay %d", i),
			At:   at.Add(time.Duration(i) * time.Minute)})
	}
	carry := buildRelayLaterSend(queued, s.location(ctx), answerLanguage(s.hello(ctx).Locale))
	if len(carry.Text) <= eventFYIBytes {
		t.Fatalf("fixture is %d bytes, not over the FYI budget", len(carry.Text))
	}
	folded, err := s.budgetQuietRelays(ctx, machine, session, "once-1", carry)
	if err != nil {
		t.Fatal(err)
	}
	if len(folded) > eventFYIBytes {
		t.Fatalf("folded block is %d bytes, over the %d-byte budget:\n%s", len(folded), eventFYIBytes, folded)
	}
	lines := strings.SplitN(folded, "\n", 3)
	body, ok := strings.CutSuffix(lines[2], "\n</persona-context>")
	if !ok || !strings.HasPrefix(lines[0], "<persona-context ") {
		t.Fatalf("folded block lost its context frame:\n%s", folded)
	}
	var summary struct {
		Excerpt string `json:"excerpt"`
		EventID string `json:"event_id"`
	}
	if err := json.Unmarshal([]byte(body), &summary); err != nil {
		t.Fatalf("folded body is not the event summary: %v\n%s", err, body)
	}
	for i, title := range titles {
		if !strings.Contains(summary.Excerpt, title) || !strings.Contains(summary.Excerpt, fmt.Sprintf("Ask %d:", i)) {
			t.Errorf("excerpt does not show relay %d (%s) and the start of its text:\n%s", i, title, summary.Excerpt)
		}
	}
	if strings.Contains(folded, "End of relay") {
		t.Error("a relay's full text went inline instead of into the event")
	}
	stored, err := d.SystemEventPayloadPage(ctx, machine, session, summary.EventID, 0, len(carry.Text)+1)
	if err != nil || string(stored) != carry.Text {
		t.Fatalf("expand_event would not return every relay in full: %v", err)
	}

	small := buildRelayLaterSend(queued[:1], s.location(ctx), answerLanguage(s.hello(ctx).Locale))
	small.Text = strings.Replace(small.Text, strings.Repeat("背景细节。", 60), "short", 1)
	if inline, err := s.budgetQuietRelays(ctx, machine, session, "once-2", small); err != nil || inline != small.Text {
		t.Fatalf("relays within the budget changed: %v\n%s", err, inline)
	}
}

// When even the shortest starts do not fit, the index lists the relays that do and counts the rest.
func TestQuietRelayIndexCountsRelaysThatDoNotFit(t *testing.T) {
	var queued []relayMsg
	for i := range 40 {
		queued = append(queued, relayMsg{From: fmt.Sprintf("conv-%02d", i), FromTitle: fmt.Sprintf("Sender %02d", i),
			Text: strings.Repeat("detail ", 80), At: time.Date(2026, 12, 17, 9, i, 0, 0, time.UTC)})
	}
	const limit = 900
	index := quietRelayIndex(relayLaterItems(queued, time.UTC), "English", limit)
	if encoded, _ := json.Marshal(index); len(encoded)-2 > limit {
		t.Fatalf("index is %d bytes encoded, over %d:\n%s", len(encoded)-2, limit, index)
	}
	shown := strings.Count(index, `From the conversation "Sender `)
	m := regexp.MustCompile(`\+(\d+) more quiet messages are in this event`).FindStringSubmatch(index)
	if shown == 0 || m == nil {
		t.Fatalf("index should list some relays and count the rest:\n%s", index)
	}
	if more, _ := strconv.Atoi(m[1]); shown+more != len(queued) {
		t.Fatalf("index lists %d and counts %d more, want %d in all:\n%s", shown, more, len(queued), index)
	}
	if quietRelayIndex(nil, "English", limit) != "" {
		t.Fatal("no relays should give no index")
	}
}

// A relay held back by the sender's wake cap goes in whole when it rides another delivery, and only the other relays are
// folded; a held relay over the relay budget, and a quiet relay with a wake_by deadline, fold as before (#34760).
func TestQuietRelayFoldKeepsWakeCapHeldRelayWhole(t *testing.T) {
	ctx := t.Context()
	d := managerDB(t)
	s, _ := newQuietServiceOn(t, d)
	const machine, session = "server", "conv1"
	at := time.Now().Add(-time.Hour)
	held := relayMsg{From: "conv-patrol", FromTitle: "Night patrol", Tool: "conversation_send", DeferredWake: true,
		Text: "Plan tonight's work.\n" + strings.Repeat("每条目标排好顺序。", 40) + "\nEnd of held relay", At: at}
	var quiet []relayMsg
	for i, title := range []string{"Release lead", "Infra duty", "Test line"} {
		quiet = append(quiet, relayMsg{From: fmt.Sprintf("conv-%d", i), FromTitle: title, Tool: "conversation_send", NoWake: true,
			Text: fmt.Sprintf("Note %d.\n", i) + strings.Repeat("背景细节。", 60) + fmt.Sprintf("\nEnd of quiet relay %d", i),
			At:   at.Add(time.Duration(i+1) * time.Minute)})
	}
	loc, language := s.location(ctx), answerLanguage(s.hello(ctx).Locale)
	fold := func(once string, first relayMsg) string {
		t.Helper()
		carry := buildRelayLaterSend(append([]relayMsg{first}, quiet...), loc, language)
		if len(carry.Text) <= eventFYIBytes {
			t.Fatalf("fixture is %d bytes, not over the FYI budget", len(carry.Text))
		}
		out, err := s.budgetQuietRelays(ctx, machine, session, once, carry)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	out := fold("once-held", held)
	if !strings.Contains(out, "End of held relay") || !strings.Contains(out, "Night patrol") {
		t.Fatalf("the held relay did not go in whole:\n%s", out)
	}
	m := regexp.MustCompile(`"event_id":"(event_[0-9a-f]{32})"`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("the other relays were not folded:\n%s", out)
	}
	stored, err := d.SystemEventPayloadPage(ctx, machine, session, m[1], 0, 64<<10)
	if err != nil || strings.Contains(string(stored), "End of held relay") {
		t.Fatalf("the folded event should hold only the other relays: %v", err)
	}
	for i, r := range quiet {
		if strings.Contains(out, fmt.Sprintf("End of quiet relay %d", i)) || !strings.Contains(out, r.FromTitle) {
			t.Errorf("quiet relay %d should be folded and listed:\n%s", i, out)
		}
		if !strings.Contains(string(stored), fmt.Sprintf("End of quiet relay %d", i)) {
			t.Errorf("expand_event would not return quiet relay %d in full", i)
		}
	}

	big := held
	big.Text = strings.Repeat("x", eventRelayBytes) + "\nEnd of held relay"
	if out := fold("once-big", big); strings.Contains(out, "End of held relay") || !strings.Contains(out, "Night patrol") {
		t.Fatalf("a held relay over the relay budget should fold and be listed:\n%s", out)
	}

	deadline := held
	deadline.WakeAt = time.Now().Add(time.Hour)
	if out := fold("once-deadline", deadline); strings.Contains(out, "End of held relay") {
		t.Fatalf("a quiet relay with a wake_by deadline should fold like other quiet relays:\n%s", out)
	}
}
