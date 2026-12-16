package voice

import (
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// meetingLateAnswerAfter is how long after a participant finished asking a question a delegated room answer
// may still be spoken aloud in a continuous meeting; past this, the topic has likely moved on so the answer
// is suppressed from speech and routed to meeting chat or the owner. Var for tests.
var meetingLateAnswerAfter = 8 * time.Second

// meetingNow returns the current time for continuous meeting etiquette checks (overridable in tests).
var meetingNow = time.Now

// meetingInterruptResumeWindow bounds how long an interrupted mid-answer waits for a silence gap before its
// unspoken remainder is dropped. Var for tests.
var meetingInterruptResumeWindow = 12 * time.Second

// meetingInterrupted holds the unspoken remainder of a continuous meeting answer cut off mid-speech.
type meetingInterrupted struct {
	question  string
	fullText  string
	remaining string
	cutAt     time.Time
	deadline  time.Time
}

// meetingTopicMovedLocked reports whether another participant spoke in the room after anchor (mu held).
func (c *conversation) meetingTopicMovedLocked(anchor time.Time) bool {
	if anchor.IsZero() {
		return false
	}
	if c.user != nil && c.userAt.After(anchor.Add(captionQuiet)) {
		return true
	}
	for i := len(c.history) - 1; i >= 0; i-- {
		h := c.history[i]
		if !h.at.After(anchor) {
			break
		}
		if h.Role == "user" && strings.TrimSpace(h.Text) != "" {
			return true
		}
	}
	return false
}

// meetingAnswerTooLateLocked reports whether a continuous meeting's delegated answer is too late to speak
// aloud (> meetingLateAnswerAfter since questionEndAt / runStart), along with elapsed time and whether the
// room already moved on (mu held).
func (c *conversation) meetingAnswerTooLateLocked(now, runStart time.Time) (tooLate bool, elapsed time.Duration, topicMoved bool) {
	m := c.meeting
	if m == nil || !m.continuous || meetingLateAnswerAfter <= 0 {
		return false, 0, false
	}
	anchor := m.questionEndAt
	if anchor.IsZero() {
		anchor = runStart
	}
	if anchor.IsZero() {
		return false, 0, false
	}
	elapsed = now.Sub(anchor)
	topicMoved = c.meetingTopicMovedLocked(anchor)
	return elapsed > meetingLateAnswerAfter, elapsed, topicMoved
}

// deferLateMeetingAnswerLocked suppresses spoken delivery of a late continuous-meeting answer, silently
// closes any open upstream tool call without triggering speech or nudge, and emits a meeting_answer_deferred
// frame so meetingbot posts the answer to meeting chat or sends it only to the owner (mu held).
func (c *conversation) deferLateMeetingAnswerLocked(delegation string, gen int, answer string, elapsed time.Duration, topicMoved bool) {
	c.cancelMeetingHoldingLocked()
	c.cancelUnvoicedHoldingTurnLocked()
	if m := c.meeting; m != nil {
		m.interrupted = nil
		m.turnLogged = true
	}
	c.sendApp(map[string]any{
		"type":        "meeting_answer_deferred",
		"reason":      "late",
		"elapsed_ms":  elapsed.Milliseconds(),
		"topic_moved": topicMoved,
		"answer":      strings.TrimSpace(answer),
	})
	c.logf("meeting answer deferred: reason=late elapsed_ms=%d topic_moved=%v", elapsed.Milliseconds(), topicMoved)

	// Silently close the open tool call on dialects where an unanswered function_call blocks the session,
	// without asking the upstream to generate spoken output (final=false).
	if delegation != "" && gen == c.gen && c.up != nil && c.w != nil && c.ready {
		up, w := c.up, c.w
		if rw, ok := w.(realtimeWire); ok {
			go func() {
				_ = c.writeUp(up, rw.reply(delegation, "Answer was ready too late and was posted to meeting chat instead. Stay silent.", false, ""))
			}()
		}
	}
}

// recordMeetingAnswerTextLocked remembers the latest room answer and question on meetingCall so an
// interruption mid-answer knows the full text even without TTS bridge piece boundaries (mu held).
func (c *conversation) recordMeetingAnswerTextLocked(question, answer string) {
	m := c.meeting
	if m == nil || !m.continuous {
		return
	}
	m.lastQuestion = strings.TrimSpace(question)
	m.lastAnswer = strings.TrimSpace(answer)
}

// captureInterruptedMeetingAnswerLocked snapshots the unspoken remainder when a non-holding answer in a
// continuous meeting is interrupted mid-speech (mu held).
func (c *conversation) captureInterruptedMeetingAnswerLocked(now time.Time, ttsRemaining string) {
	m := c.meeting
	if m == nil || !m.continuous {
		return
	}
	// Never resume a holding line ("One moment, checking").
	if m.turnKind == "holding" || (m.holdingGen != 0 && c.ttsCurGen == m.holdingGen) {
		return
	}
	full := strings.TrimSpace(c.ttsFedText)
	if full == "" && c.asst != nil {
		full = strings.TrimSpace(c.asst.text)
	}
	if full == "" {
		full = m.lastAnswer
	}
	rem := strings.TrimSpace(ttsRemaining)
	if rem == "" && full != "" {
		spoken := ""
		if c.asst != nil {
			spoken = strings.TrimSpace(c.asst.text)
		}
		rem = estimateUnspokenRemainder(full, spoken, now, c.pace.playEnd, c.replyAudio.totalDuration())
	}
	if rem == "" {
		return
	}
	m.interrupted = &meetingInterrupted{
		question:  m.lastQuestion,
		fullText:  full,
		remaining: rem,
		cutAt:     now,
		deadline:  now.Add(meetingInterruptResumeWindow),
	}
	c.logf("meeting interrupted answer: captured remaining_runes=%d", utf8.RuneCountInString(rem))
}

func estimateUnspokenRemainder(full, spoken string, now, playEnd time.Time, totalAudio time.Duration) string {
	full = strings.TrimSpace(full)
	if full == "" {
		return ""
	}
	// If we have a longer canonical answer than what the upstream emitted before cut-in, take the tail.
	if spoken != "" && len(full) > len(spoken)+8 && strings.HasPrefix(full, spoken) {
		return strings.TrimSpace(full[len(spoken):])
	}
	// Otherwise estimate by unplayed audio fraction when playback had meaningful audio remaining.
	if totalAudio <= 0 || !now.Before(playEnd) {
		return ""
	}
	remDur := playEnd.Sub(now)
	if remDur < 400*time.Millisecond {
		return ""
	}
	playedFrac := 1.0 - float64(remDur)/float64(totalAudio)
	if playedFrac < 0 {
		playedFrac = 0
	}
	if playedFrac >= 0.85 {
		return ""
	}
	runes := []rune(full)
	cutIdx := int(float64(len(runes)) * playedFrac)
	if cutIdx <= 0 {
		return full
	}
	if cutIdx >= len(runes) {
		return ""
	}
	// Advance to a clean clause/word boundary when possible so resumption sounds natural.
	for i := cutIdx; i < len(runes) && i < cutIdx+16; i++ {
		if strings.ContainsRune(".,;:!?，。；：！？ ", runes[i]) { // i18n-ignore: sentence boundary punctuation
			cutIdx = i + 1
			break
		}
	}
	if cutIdx >= len(runes) {
		return ""
	}
	return strings.TrimSpace(string(runes[cutIdx:]))
}

// maybeResumeInterruptedMeetingLocked checks at a silence gap whether a previously interrupted continuous
// meeting answer is still relevant; if so it speaks only the remaining text, otherwise it drops it (mu held).
func (c *conversation) maybeResumeInterruptedMeetingLocked(now time.Time) {
	m := c.meeting
	if m == nil || !m.continuous || m.interrupted == nil || c.closed {
		return
	}
	ir := m.interrupted
	if now.After(ir.deadline) || strings.TrimSpace(ir.remaining) == "" {
		m.interrupted = nil
		c.logf("meeting interrupted answer: dropped reason=expired")
		return
	}
	// Wait until the room is actually quiet and no reply is underway.
	if c.replying || c.user != nil || (!c.pace.voice.IsZero() && now.Sub(c.pace.voice) < captionQuiet) {
		return
	}
	if c.tts != nil && c.tts.Active() {
		return
	}
	// If the upstream already started a newer reply after cutAt, the conversation moved on.
	if c.modelAt.After(ir.cutAt) {
		m.interrupted = nil
		c.logf("meeting interrupted answer: dropped reason=superseded")
		return
	}
	var intervening []string
	for i := len(c.history) - 1; i >= 0; i-- {
		h := c.history[i]
		if !h.at.After(ir.cutAt) {
			break
		}
		if h.Role == "user" && strings.TrimSpace(h.Text) != "" {
			intervening = append(intervening, strings.TrimSpace(h.Text))
		}
	}
	slices.Reverse(intervening)

	if !interruptedAnswerStillRelevant(ir.question, ir.fullText, intervening) {
		m.interrupted = nil
		c.logf("meeting interrupted answer: dropped reason=irrelevant")
		return
	}

	rem := ir.remaining
	m.interrupted = nil
	c.logf("meeting interrupted answer: resumed remaining_runes=%d", utf8.RuneCountInString(rem))

	if c.tts != nil {
		gen := c.tts.EnqueueTurn(c.voice)
		if gen != 0 {
			c.ttsLastGen = gen
			c.ttsTurns = append(c.ttsTurns, &ttsCallTurn{
				gen:       gen,
				startedAt: now,
				cancelCh:  make(chan struct{}),
			})
			c.tts.Feed(gen, rem)
			c.tts.EndText(gen)
		}
		return
	}
	if c.sayable() && c.w != nil && c.up != nil {
		c.queue = append(c.queue, &sentWords{
			words:  plainWords("Continue seamlessly with only the remaining part of your interrupted answer: " + rem),
			queued: now,
		})
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}

var interruptDropCues = []string{
	"stop", "never mind", "nevermind", "got it", "okay thanks", "ok thanks", "that's enough",
	"move on", "moving on", "next topic", "skip", "cancel", "forget it",
	"算了", "不用了", "行了", "知道了", "好的谢谢", "可以了", "停一下", "别说了", "下一个", "换个话题", "跳过", // i18n-ignore: spoken interruption stop/topic-shift cues
	"大丈夫", "結構です", "わかりました", "次へ", "やめて", // i18n-ignore: spoken interruption stop/topic-shift cues
}

// interruptedAnswerStillRelevant decides whether an interrupted answer's remainder is still worth saying
// at the next silence gap given the intervening room utterances.
func interruptedAnswerStillRelevant(question, fullAnswer string, intervening []string) bool {
	if len(intervening) == 0 {
		return true // brief noise/cough/untranscribed cut-in
	}
	joined := strings.ToLower(strings.Join(intervening, " "))
	for _, cue := range interruptDropCues {
		if strings.Contains(joined, cue) {
			return false
		}
	}
	// If multiple utterances or a long new turn occurred without sharing keywords with the Q&A, the topic moved on.
	words := strings.Fields(joined)
	if len(intervening) >= 2 || len(words) > 12 || utf8.RuneCountInString(joined) > 60 {
		return sharesTopicTokens(question+" "+fullAnswer, joined)
	}
	return true
}

var topicStopwords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "that": {}, "this": {}, "from": {}, "have": {},
	"about": {}, "into": {}, "will": {}, "would": {}, "could": {}, "should": {}, "there": {},
	"their": {}, "what": {}, "when": {}, "where": {}, "which": {}, "they": {}, "them": {},
	"then": {}, "than": {}, "been": {}, "were": {}, "your": {}, "just": {}, "also": {},
	"more": {}, "some": {}, "only": {}, "very": {}, "after": {}, "before": {}, "here": {},
	"over": {}, "under": {}, "talk": {}, "team": {}, "plan": {}, "open": {}, "three": {},
}

func sharesTopicTokens(ref, candidate string) bool {
	refLower := strings.ToLower(ref)
	for _, tok := range strings.Fields(candidate) {
		tok = strings.Trim(tok, ".,!?;:\"'()[]{}，。！？；：（）") // i18n-ignore: punctuation trim
		if utf8.RuneCountInString(tok) < 4 {
			continue
		}
		if _, stop := topicStopwords[tok]; stop {
			continue
		}
		if strings.Contains(refLower, tok) {
			return true
		}
	}
	return false
}

// latestUserCaptionLocked returns the most recent room utterance text (open caption or latest user history) (mu held).
func (c *conversation) latestUserCaptionLocked() string {
	if c.user != nil && strings.TrimSpace(c.user.text) != "" {
		return strings.TrimSpace(c.user.text)
	}
	for i := len(c.history) - 1; i >= 0; i-- {
		if c.history[i].Role == "user" && strings.TrimSpace(c.history[i].Text) != "" {
			return strings.TrimSpace(c.history[i].Text)
		}
	}
	return ""
}

// shouldSuppressOwnerAskedDelegationLocked reports whether the latest room utterance addressed the owner
// (by name or alias) rather than the bot, so the bot must not answer for the owner (mu held).
func (c *conversation) shouldSuppressOwnerAskedDelegationLocked() bool {
	m := c.meeting
	if m == nil || !m.continuous || len(m.ownerNames) == 0 {
		return false
	}
	caption := c.latestUserCaptionLocked()
	if caption == "" {
		return false
	}
	asstName := strings.TrimSpace(m.toldIn.Assistant)
	botNames := mergeWakeNames(m.wakeNames, asstName)
	if len(botNames) == 0 {
		botNames = []string{"Persona"}
		if asstName != "" {
			botNames = append(botNames, asstName)
		}
	}
	return addressesOwnerNotBot(caption, m.ownerNames, botNames)
}

// addressesOwnerNotBot returns true when text contains one of ownerNames (with word boundaries for Latin)
// and does NOT contain any of botNames (so questions aimed at the owner are never answered by the bot).
func addressesOwnerNotBot(text string, ownerNames, botNames []string) bool {
	if strings.TrimSpace(text) == "" || len(ownerNames) == 0 {
		return false
	}
	for _, b := range botNames {
		if voiceContainsName(text, b) {
			return false
		}
	}
	for _, o := range ownerNames {
		if voiceContainsName(text, o) {
			return true
		}
	}
	return false
}

func voiceContainsName(text, name string) bool {
	needle := strings.ToLower(strings.TrimSpace(name))
	if needle == "" {
		return false
	}
	hay := strings.ToLower(text)
	latin := true
	for _, r := range needle {
		if r >= 0x2E80 {
			latin = false
			break
		}
	}
	offset := 0
	for {
		idx := strings.Index(hay[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		if !latin && utf8.RuneCountInString(needle) > 1 {
			return true
		}
		beforeOK := start == 0
		if !beforeOK {
			r, _ := utf8.DecodeLastRuneInString(hay[:start])
			beforeOK = !(r < 0x2E80 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'))
		}
		afterOK := end >= len(hay)
		if !afterOK {
			r, _ := utf8.DecodeRuneInString(hay[end:])
			afterOK = !(r < 0x2E80 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'))
		}
		if beforeOK && afterOK {
			return true
		}
		offset = start + 1
	}
}

func (s *replyAudio) totalDuration() time.Duration {
	if s == nil || s.rate <= 0 || s.bytes <= 0 {
		return 0
	}
	return time.Duration(int64(s.bytes/2) * int64(time.Second) / int64(s.rate))
}
