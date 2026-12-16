package botcard

import (
	"encoding/json"
	"net/url"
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
		card.PageLink(i18n.T(resolved, "botcard-meeting.open_live"), u)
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

// DetectMeetingMentionCard reports whether interactive card JSON represents a live meeting mention
// alert card (Card JSON 2.0 or Feishu's flattened read-back representation) and returns its
// validated recording_id and mention_id when available.
func DetectMeetingMentionCard(content string) (recordingID, mentionID string, ok bool) {
	var v any
	if json.Unmarshal([]byte(content), &v) != nil {
		return "", "", false
	}
	found := false
	mentionTags := meetingMentionCardTags()
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			if act, _ := t["a"].(string); act == "meeting_mention_action" {
				found = true
				if rec, _ := t["rec"].(string); recordingID == "" && isSafeCardRefID(rec) {
					recordingID = rec
				}
				if mid, _ := t["mid"].(string); mentionID == "" && isSafeCardRefID(mid) {
					mentionID = mid
				}
			}
			if name, _ := t["name"].(string); name != "" {
				for _, prefix := range []string{"mention_relay_", "submit_relay_"} {
					if rest, cut := strings.CutPrefix(name, prefix); cut {
						found = true
						if mentionID == "" && isSafeCardRefID(rest) {
							mentionID = rest
						}
					}
				}
			}
			if tags, isList := t["text_tag_list"].([]any); isList {
				for _, rawTag := range tags {
					if m, isMap := rawTag.(map[string]any); isMap {
						if txt, isTxt := m["text"].(map[string]any); isTxt {
							if s, _ := txt["content"].(string); mentionTags[strings.TrimSpace(s)] {
								found = true
							}
						}
					}
				}
			}
			for _, k := range []string{"url", "href", "default_url", "pc_url"} {
				if rawURL, _ := t[k].(string); rawURL != "" && recordingID == "" {
					if rec := recordingIDFromCardURL(rawURL); rec != "" {
						recordingID = rec
					}
				}
			}
			for _, sub := range t {
				walk(sub)
			}
		case []any:
			for _, sub := range t {
				walk(sub)
			}
		}
	}
	walk(v)
	if found {
		return recordingID, mentionID, true
	}
	// Feishu's message read-back API flattens interactive cards into {"title","elements":[[...]]},
	// stripping Card 2.0 callback values and header tags. Detect mention cards from rendered markers.
	rendered := cardText(content, nil)
	if matchesFlattenedMeetingMentionCard(rendered) {
		return recordingID, mentionID, true
	}
	return "", "", false
}

func isSafeCardRefID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func recordingIDFromCardURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	idx := strings.Index(u.Path, "/recordings/")
	if idx < 0 {
		return ""
	}
	rest := u.Path[idx+len("/recordings/"):]
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	if isSafeCardRefID(rest) {
		return rest
	}
	return ""
}

func meetingMentionCardTags() map[string]bool {
	tags := map[string]bool{}
	for _, l := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		tags[i18n.T(l, "botcard-meeting.mention_tag")] = true
		tags[i18n.T(l, "botcard-meeting.mention_question_tag")] = true
		tags[i18n.T(l, "botcard-meeting.mention_status_keep")] = true
		tags[i18n.T(l, "botcard-meeting.mention_status_relayed")] = true
		tags[i18n.T(l, "botcard-meeting.mention_status_joining")] = true
	}
	return tags
}

func matchesFlattenedMeetingMentionCard(rendered string) bool {
	if rendered == "" {
		return false
	}
	for _, l := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		if hint := i18n.T(l, "botcard-meeting.mention_reply_hint"); hint != "" && strings.Contains(rendered, hint) {
			return true
		}
		if before := i18n.T(l, "botcard-meeting.mention_before_label"); before != "" && strings.Contains(rendered, before) {
			return true
		}
		if after := i18n.T(l, "botcard-meeting.mention_after_label"); after != "" && strings.Contains(rendered, after) {
			return true
		}
		keep := i18n.T(l, "botcard-meeting.mention_btn_keep")
		joining := i18n.T(l, "botcard-meeting.mention_btn_joining")
		if keep != "" && joining != "" && strings.Contains(rendered, keep) && strings.Contains(rendered, joining) {
			return true
		}
		for _, prefix := range []string{
			strings.TrimSuffix(i18n.T(l, "botcard-meeting.mention_relayed_spoken_note", i18n.Args{"text": ""}), " "),
			strings.TrimSuffix(i18n.T(l, "botcard-meeting.mention_relayed_chat_note", i18n.Args{"text": ""}), " "),
		} {
			if prefix != "" && strings.Contains(rendered, prefix) {
				return true
			}
		}
	}
	for _, line := range strings.Split(rendered, "\n") {
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), cardLabel))
		trimmed = strings.TrimLeft(trimmed, "*")
		if strings.HasPrefix(trimmed, "▶ ") {
			return true
		}
	}
	return false
}
