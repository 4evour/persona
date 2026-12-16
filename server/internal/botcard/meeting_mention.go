package botcard

import (
	"strings"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

// BuildMeetingMentionCard renders a Feishu Card JSON 2.0 alert sent to the owner when someone mentions
// their name, alias, or a watch-list term during a live meeting. It includes ~30 s of transcript before
// and after the mention plus quick actions: Keep listening, I am joining now, and Say this for me.
func BuildMeetingMentionCard(lang i18n.Lang, m recordingwire.LiveMention, webBase string) *Card {
	resolved := meetingCardLang(lang)
	title := oneLine(m.Title)
	if title == "" {
		title = i18n.T(resolved, "botcard-meeting.default_title")
	}
	title = clipRunes(title, 60)

	template := Orange
	tagLabel := i18n.T(resolved, "botcard-meeting.mention_tag")
	tagColor := Orange
	summary := i18n.T(resolved, "botcard-meeting.mention_summary", i18n.Args{"title": title, "matched": oneLine(m.Matched)})
	if m.Kind == recordingwire.MentionOwnerQuestion {
		template = Red
		tagLabel = i18n.T(resolved, "botcard-meeting.mention_question_tag")
		tagColor = Red
		summary = i18n.T(resolved, "botcard-meeting.mention_question_summary", i18n.Args{"title": title})
	}
	switch m.Status {
	case recordingwire.MentionStatusKeepListening:
		template, tagColor = Blue, Blue
		tagLabel = i18n.T(resolved, "botcard-meeting.mention_status_keep")
	case recordingwire.MentionStatusRelayed:
		template, tagColor = Green, Green
		tagLabel = i18n.T(resolved, "botcard-meeting.mention_status_relayed")
	case recordingwire.MentionStatusJoining:
		template, tagColor = Green, Green
		tagLabel = i18n.T(resolved, "botcard-meeting.mention_status_joining")
	}

	card := NewCard(title, template, summary).Tag(tagLabel, tagColor)
	if matched := oneLine(m.Matched); matched != "" {
		sub := i18n.T(resolved, "botcard-meeting.mention_matched_subtitle", i18n.Args{"matched": matched})
		if spk := oneLine(m.Speaker); spk != "" {
			sub = i18n.T(resolved, "botcard-meeting.mention_matched_speaker_subtitle", i18n.Args{"speaker": spk, "matched": matched})
		}
		card.Subtitle(sub)
	}

	if excerpt := formatMentionExcerpt(resolved, m); excerpt != "" {
		card.Markdown(excerpt)
	}

	if m.Status == recordingwire.MentionStatusPending {
		recID := string(m.RecordingID)
		mid := string(m.ID)
		card.Buttons(
			Btn(i18n.T(resolved, "botcard-meeting.mention_btn_keep"), Default, map[string]any{
				"a": "meeting_mention_action", "rec": recID, "mid": mid, "act": string(recordingwire.MentionActionKeepListening),
			}),
			Btn(i18n.T(resolved, "botcard-meeting.mention_btn_joining"), Primary, map[string]any{
				"a": "meeting_mention_action", "rec": recID, "mid": mid, "act": string(recordingwire.MentionActionJoining),
			}),
		)
		card.Form("mention_relay_"+mid,
			[]any{Input("text", "", i18n.T(resolved, "botcard-meeting.mention_relay_placeholder"), false)},
			Submit(i18n.T(resolved, "botcard-meeting.mention_btn_relay"), Default, "submit_relay_"+mid, map[string]any{
				"a": "meeting_mention_action", "rec": recID, "mid": mid, "act": string(recordingwire.MentionActionRelay),
			}),
		)
		card.Note(i18n.T(resolved, "botcard-meeting.mention_reply_hint"))
	} else if m.Status == recordingwire.MentionStatusRelayed && strings.TrimSpace(m.RelayedText) != "" {
		key := "botcard-meeting.mention_relayed_chat_note"
		if m.RelayDelivery == recordingwire.RelayDeliverySpoken {
			key = "botcard-meeting.mention_relayed_spoken_note"
		}
		card.Note(i18n.T(resolved, key, i18n.Args{"text": clipRunes(oneLine(m.RelayedText), 140)}))
	}

	if u := meetingRecordingURL(webBase, string(m.RecordingID)); u != "" {
		card.PageLink(i18n.T(resolved, "botcard-meeting.open_in_persona"), u)
	}
	return card
}

func formatMentionExcerpt(lang i18n.Lang, m recordingwire.LiveMention) string {
	var lines []string
	if len(m.Before) > 0 {
		lines = append(lines, "**"+EscapeMarkdown(i18n.T(lang, "botcard-meeting.mention_before_label"))+"**")
		for _, b := range m.Before {
			lines = append(lines, "- "+EscapeMarkdown(clipRunes(formatMentionCardLine(b), 160)))
		}
	}
	trigger := formatMentionCardLine(recordingwire.MentionLine{Speaker: m.Speaker, Text: m.Text})
	if trigger != "" {
		lines = append(lines, "**▶ "+EscapeMarkdown(clipRunes(trigger, 200))+"**")
	}
	if len(m.After) > 0 {
		lines = append(lines, "**"+EscapeMarkdown(i18n.T(lang, "botcard-meeting.mention_after_label"))+"**")
		for _, a := range m.After {
			lines = append(lines, "- "+EscapeMarkdown(clipRunes(formatMentionCardLine(a), 160)))
		}
	}
	return strings.Join(lines, "\n")
}

func formatMentionCardLine(l recordingwire.MentionLine) string {
	txt := oneLine(l.Text)
	if txt == "" {
		return ""
	}
	if spk := oneLine(l.Speaker); spk != "" {
		return spk + ": " + txt
	}
	return txt
}
