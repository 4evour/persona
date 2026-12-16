package botcard

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

func TestMeetingMentionCardLabelsTranslatedAcrossLocales(t *testing.T) {
	for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		card := BuildMeetingMentionCard(lang, recordingwire.LiveMention{
			ID:          "mnt-1",
			RecordingID: "rec-1",
			Kind:        recordingwire.MentionOwnerName,
			Matched:     "Alice",
			Text:        "Alice owns it",
			AfterReady:  true,
			Status:      recordingwire.MentionStatusPending,
		}, "https://hub.example.test")
		js := card.JSON()
		if strings.Contains(js, "botcard-meeting.") {
			t.Errorf("%s card leaked an untranslated botcard-meeting key: %s", lang, js)
		}
	}
}
