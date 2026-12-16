package assistantwire

import "testing"

func TestApplyMeetingPushMeta(t *testing.T) {
	t.Run("reminder", func(t *testing.T) {
		p := map[string]any{"aps": map[string]any{}}
		ApplyMeetingPushMeta(p, MeetingReminderKeyPrefix+"rec-1:quiet")
		if p["aps"].(map[string]any)["category"] != MeetingReminderCategory {
			t.Fatalf("unexpected reminder category: %+v", p)
		}
		if _, hasMention := p["mention_id"]; hasMention {
			t.Fatalf("reminder must not set mention_id: %+v", p)
		}
	})
	t.Run("mention", func(t *testing.T) {
		p := map[string]any{"aps": map[string]any{}}
		ApplyMeetingPushMeta(p, MeetingMentionKeyPrefix+"rec-1:mnt-42")
		if p["aps"].(map[string]any)["category"] != MeetingMentionCategory {
			t.Fatalf("unexpected mention category: %+v", p)
		}
		if p["mention_id"] != "mnt-42" {
			t.Fatalf("expected mention_id=mnt-42, got %+v", p)
		}
	})
}
