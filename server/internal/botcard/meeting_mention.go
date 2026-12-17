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
	if matchesFlattenedMeetingMentionCard(rendered, recordingID != "") {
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
	add := func(label string) {
		if label = strings.TrimSpace(label); label != "" {
			tags[label] = true
			// Card.Tag clips tag labels at 12 runes (botcard/card_kit.go).
			tags[clipRunes(label, 12)] = true
		}
	}
	for _, l := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		add(i18n.T(l, "botcard-meeting.mention_tag"))
		add(i18n.T(l, "botcard-meeting.mention_question_tag"))
		add(i18n.T(l, "botcard-meeting.mention_status_keep"))
		add(i18n.T(l, "botcard-meeting.mention_status_relayed"))
		add(i18n.T(l, "botcard-meeting.mention_status_joining"))
	}
	return tags
}

func matchesFlattenedMeetingMentionCard(rendered string, hasRecordingURL bool) bool {
	if rendered == "" {
		return false
	}
	hasPlayLine := false
	for _, line := range strings.Split(rendered, "\n") {
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), cardLabel))
		trimmed = strings.TrimLeft(trimmed, "*")
		if strings.HasPrefix(trimmed, "▶ ") {
			hasPlayLine = true
			break
		}
	}
	if hasPlayLine && hasRecordingURL {
		return true
	}
	for _, l := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		if hint := i18n.T(l, "botcard-meeting.mention_reply_hint"); hint != "" && strings.Contains(rendered, hint) {
			return true
		}
		if hasPlayLine {
			if before := i18n.T(l, "botcard-meeting.mention_before_label"); before != "" && strings.Contains(rendered, before) {
				return true
			}
			if after := i18n.T(l, "botcard-meeting.mention_after_label"); after != "" && strings.Contains(rendered, after) {
				return true
			}
			if openLive := i18n.T(l, "botcard-meeting.open_live"); openLive != "" && strings.Contains(rendered, openLive) {
				return true
			}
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
	return false
}

// IsDegradedCardWithTitle reports whether interactive card JSON is Feishu's degraded Card JSON 2.0
// read-back (non-empty header title plus only image/blank nodes and a single client-upgrade or
// unsupported-card placeholder text) whose stripped body could have been an unregistered meeting
// alert, live card, or audio grant. Untitled degraded cards (ordinary Markdown answer cards) return false.
func IsDegradedCardWithTitle(content string) bool {
	var card struct {
		Title    string       `json:"title"`
		Elements [][]richNode `json:"elements"`
	}
	if json.Unmarshal([]byte(content), &card) != nil || strings.TrimSpace(card.Title) == "" {
		return false
	}
	if len(card.Elements) == 0 || len(card.Elements) > 3 {
		return false
	}
	var textParts []string
	for _, row := range card.Elements {
		for _, n := range row {
			switch n.Tag {
			case "img", "media":
				continue
			case "text":
				if s := strings.TrimSpace(n.Text); s != "" {
					textParts = append(textParts, s)
				}
			default:
				return false
			}
		}
	}
	if len(textParts) != 1 {
		return false
	}
	lower := strings.ToLower(textParts[0])
	for _, marker := range []string{
		"请升级",  // i18n-ignore: Feishu Card 2.0 degraded read-back placeholder
		"請升級",  // i18n-ignore: Feishu Card 2.0 degraded read-back placeholder
		"最新版本", // i18n-ignore: Feishu Card 2.0 degraded read-back placeholder
		"please upgrade",
		"upgrade to the latest",
		"update the app",
		"not supported",
		"最新バージョン", // i18n-ignore: Feishu Card 2.0 degraded read-back placeholder
		"アップグレード", // i18n-ignore: Feishu Card 2.0 degraded read-back placeholder
		"업그레이드",   // i18n-ignore: Feishu Card 2.0 degraded read-back placeholder
		"최신 버전",   // i18n-ignore: Feishu Card 2.0 degraded read-back placeholder
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// IsPossibleMeetingCardReadBack reports whether an unregistered interactive card read-back could be a
// meeting card whose body was either degraded to a client-upgrade placeholder (with a non-empty title)
// or flattened in a reduced status state (such as a "keep listening" mention alert with no context or
// live link: a non-empty title, a mention subtitle row, and a following "▶ <speaker>: ..." line).
func IsPossibleMeetingCardReadBack(content string) bool {
	if IsDegradedCardWithTitle(content) {
		return true
	}
	var card struct {
		Title    string       `json:"title"`
		Elements [][]richNode `json:"elements"`
	}
	if json.Unmarshal([]byte(content), &card) != nil || strings.TrimSpace(card.Title) == "" || len(card.Elements) < 2 {
		return false
	}
	sawMentionSubtitle := false
	for _, row := range card.Elements {
		var b strings.Builder
		writeNodes(&b, row, nil, nil)
		line := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(b.String()), "*"))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "▶ ") {
			if sawMentionSubtitle && (strings.Contains(line, ": ") || strings.Contains(line, "：")) {
				return true
			}
			continue
		}
		if hasMeetingMentionSubtitle(line) {
			sawMentionSubtitle = true
		}
	}
	return false
}

func hasMeetingMentionSubtitle(line string) bool {
	for _, marker := range []string{
		" mentioned ",
		"Matched:",
		" 提到了 ", // i18n-ignore: flattened meeting mention alert subtitle
		"命中：",   // i18n-ignore: flattened meeting mention alert subtitle
		"に言及",   // i18n-ignore: flattened meeting mention alert subtitle
		"一致：",   // i18n-ignore: flattened meeting mention alert subtitle
	} {
		if strings.Contains(line, marker) {
			return true
		}
	}
	return false
}

// IsMeetingDerivedBotText reports whether a plain text message authored by the bot matches a
// meeting-derived owner DM template (late_answer_owner_dm or caption_answer) in any supported locale.
func IsMeetingDerivedBotText(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	for _, l := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		if matchesTemplate2(text, i18n.T(l, "botcard-meeting.late_answer_owner_dm", i18n.Args{"title": "\x00A\x00", "answer": "\x00B\x00"})) {
			return true
		}
		if matchesTemplate4(text, i18n.T(l, "botcard-meeting.caption_answer", i18n.Args{"title": "\x00A\x00", "speaker": "\x00B\x00", "heard": "\x00C\x00", "answer": "\x00D\x00"})) {
			return true
		}
	}
	return false
}

func matchesTemplate2(text, tmpl string) bool {
	p0, rest, ok := strings.Cut(tmpl, "\x00A\x00")
	if !ok {
		return false
	}
	p1, p2, ok := strings.Cut(rest, "\x00B\x00")
	if !ok || p1 == "" {
		return false
	}
	if !strings.HasPrefix(text, p0) {
		return false
	}
	rem := text[len(p0):]
	idx := strings.Index(rem, p1)
	if idx < 0 {
		return false
	}
	return p2 == "" || strings.HasSuffix(rem[idx+len(p1):], p2)
}

func matchesTemplate4(text, tmpl string) bool {
	p0, r1, ok := strings.Cut(tmpl, "\x00A\x00")
	if !ok {
		return false
	}
	p1, r2, ok := strings.Cut(r1, "\x00B\x00")
	if !ok {
		return false
	}
	p2, r3, ok := strings.Cut(r2, "\x00C\x00")
	if !ok {
		return false
	}
	p3, p4, ok := strings.Cut(r3, "\x00D\x00")
	if !ok || p2 == "" || p3 == "" {
		return false
	}
	if !strings.HasPrefix(text, p0) {
		return false
	}
	rem := text[len(p0):]
	for _, lit := range []string{p1, p2, p3} {
		idx := strings.Index(rem, lit)
		if idx < 0 {
			return false
		}
		rem = rem[idx+len(lit):]
	}
	return p4 == "" || strings.HasSuffix(rem, p4)
}
