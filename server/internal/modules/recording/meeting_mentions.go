package recording

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

const (
	watchListSettingKey = recordingwire.WatchListSettingKey
	assistantSettingKey = "assistant"

	defaultMentionAfterWindow   = 30 * time.Second
	defaultMentionCooldown      = 45 * time.Second
	defaultMentionMeetingWindow = 2 * time.Minute
	defaultMentionMaxPerMeeting = 6
	mentionBeforeSec            = 30.0
	mentionAfterSec             = 30.0
	mentionExcerptMaxLines      = 16
	mentionExcerptMaxRunes      = 1200
	mentionMaxStored            = 40
	maxWatchListBody            = 16 << 10
	maxMentionActionBody        = 16 << 10
)

// mentionBook tracks live mention alerts per recording, their before/after collection timers, and owner action state.
type mentionBook struct {
	mu          sync.Mutex
	afterWindow time.Duration
	cooldown    time.Duration
	byRec       map[string]*recordingMentions
	stopped     bool
}

type recordingMentions struct {
	checked           int
	muted             bool
	rev               int64
	lastHit           map[string]time.Time
	lastAlertAt       time.Time
	questionBurstUsed bool
	alertsPushed      int
	pendingID         recordingwire.MentionID
	botNames          []string
	items             []recordingwire.LiveMention
	timers            map[recordingwire.MentionID]func() bool
	idxByID           map[recordingwire.MentionID]int
}

// SetMentionTimings overrides the after-context collection window and per-term debounce cooldown (for tests).
func (s *Recordings) SetMentionTimings(afterWindow, cooldown time.Duration) {
	s.mentions.mu.Lock()
	if afterWindow > 0 {
		s.mentions.afterWindow = afterWindow
	}
	if cooldown > 0 {
		s.mentions.cooldown = cooldown
	}
	s.mentions.mu.Unlock()
}

func (s *Recordings) mentionTimings() (afterWindow, cooldown time.Duration) {
	s.mentions.mu.Lock()
	afterWindow, cooldown = s.mentions.afterWindow, s.mentions.cooldown
	s.mentions.mu.Unlock()
	if afterWindow <= 0 {
		afterWindow = defaultMentionAfterWindow
	}
	if cooldown <= 0 {
		cooldown = defaultMentionCooldown
	}
	return afterWindow, cooldown
}

func (s *Recordings) hostAfter(d time.Duration, fn func()) func() bool {
	if s.h != nil {
		if _, after := s.h.FeedClock(); after != nil {
			return after(d, fn)
		}
	}
	return time.AfterFunc(d, fn).Stop
}

func (s *Recordings) stopMentionTimers() {
	s.mentions.mu.Lock()
	s.mentions.stopped = true
	for _, rm := range s.mentions.byRec {
		for id, stop := range rm.timers {
			if stop != nil {
				stop()
			}
			delete(rm.timers, id)
		}
	}
	s.mentions.mu.Unlock()
}

func (s *Recordings) recordingMentionsLocked(recID string) *recordingMentions {
	if s.mentions.byRec == nil {
		s.mentions.byRec = map[string]*recordingMentions{}
	}
	rm := s.mentions.byRec[recID]
	if rm == nil {
		rm = &recordingMentions{
			lastHit: map[string]time.Time{},
			timers:  map[recordingwire.MentionID]func() bool{},
			idxByID: map[recordingwire.MentionID]int{},
		}
		s.mentions.byRec[recID] = rm
	}
	return rm
}

// WatchList returns the owner's persisted meeting watch list terms.
func (s *Recordings) WatchList(ctx context.Context) recordingwire.MeetingWatchList {
	if s == nil || s.h == nil {
		return recordingwire.MeetingWatchList{Terms: []string{}}
	}
	var stored recordingwire.MeetingWatchList
	if ok, err := s.h.Setting(ctx, watchListSettingKey, &stored); err != nil || !ok {
		return recordingwire.MeetingWatchList{Terms: []string{}}
	}
	return recordingwire.MeetingWatchList{Terms: recordingwire.NormalizeWatchTerms(stored.Terms)}
}

// SetWatchList normalizes and persists the owner's meeting watch list terms.
func (s *Recordings) SetWatchList(ctx context.Context, terms []string) (recordingwire.MeetingWatchList, error) {
	clean := recordingwire.NormalizeWatchTerms(terms)
	wl := recordingwire.MeetingWatchList{Terms: clean}
	if s == nil || s.h == nil {
		return wl, nil
	}
	if err := s.h.PutSetting(ctx, watchListSettingKey, wl); err != nil {
		return recordingwire.MeetingWatchList{}, err
	}
	return wl, nil
}

type watchProfile struct {
	ownerName    string
	ownerAliases []string
	ownerNames   []string
	watchTerms   []string
}

func (s *Recordings) ownerWatchProfile(ctx context.Context) watchProfile {
	var p watchProfile
	if s == nil || s.h == nil {
		return p
	}
	p.ownerName = strings.TrimSpace(s.h.Owner(ctx))
	var asst struct {
		OwnerAliases []string `json:"owner_aliases,omitempty"`
	}
	if ok, err := s.h.Setting(ctx, assistantSettingKey, &asst); err == nil && ok {
		p.ownerAliases = recordingwire.NormalizeWatchTerms(asst.OwnerAliases)
	}
	var combined []string
	if p.ownerName != "" {
		combined = append(combined, p.ownerName)
	}
	combined = append(combined, p.ownerAliases...)
	p.ownerNames = recordingwire.NormalizeWatchTerms(combined)
	p.watchTerms = s.WatchList(ctx).Terms
	return p
}

// MentionsSnapshot returns recording id's detected live mentions and revision.
func (s *Recordings) MentionsSnapshot(recID string) ([]recordingwire.LiveMention, int64) {
	s.mentions.mu.Lock()
	defer s.mentions.mu.Unlock()
	rm := s.mentions.byRec[recID]
	if rm == nil || len(rm.items) == 0 {
		return []recordingwire.LiveMention{}, 0
	}
	out := make([]recordingwire.LiveMention, len(rm.items))
	for i, it := range rm.items {
		it.Before = slices.Clone(it.Before)
		it.After = slices.Clone(it.After)
		out[i] = it
	}
	return out, rm.rev
}

// onLiveUpdated hooks into Writers.OnLive: kicks the meeting feeder and scans newly appended lines for mentions.
func (s *Recordings) onLiveUpdated(id string) {
	s.meetingKick(id)
	s.scanMentions(id)
}

// scanMentions scans new live segments of recording id for owner names/aliases or watch-list terms.
// Works uniformly for both hub-ASR lines and caption-fallback uploads.
func (s *Recordings) scanMentions(id string) {
	if s == nil || s.h == nil || strings.TrimSpace(id) == "" {
		return
	}
	ctx := s.runCtx()
	if ctx.Err() != nil {
		return
	}
	e, err := s.kbGet(ctx)
	if err != nil {
		return
	}
	l, rec, err := writersOf(e).LiveRead(id)
	if err != nil || rec.Kind != recordingwire.RecordingMeeting {
		return
	}
	ended := rec.Complete || rec.EndedAt != nil || rec.Stopped()
	if ended {
		s.flushPendingMentions(id)
		return
	}

	profile := s.ownerWatchProfile(ctx)
	if len(profile.ownerNames) == 0 && len(profile.watchTerms) == 0 {
		return
	}
	afterWindow, cooldown := s.mentionTimings()
	now := s.hostNow()
	title := liveMeetingTitle(rec)

	var newlyScheduled []recordingwire.MentionID
	s.mentions.mu.Lock()
	if s.mentions.stopped {
		s.mentions.mu.Unlock()
		return
	}
	rm := s.recordingMentionsLocked(id)
	from := rm.checked
	if from > len(l.Segments) {
		from = len(l.Segments)
	}
	if from >= len(l.Segments) {
		s.mentions.mu.Unlock()
		return
	}
	rm.checked = len(l.Segments)

	for i := from; i < len(l.Segments); i++ {
		seg := l.Segments[i]
		speaker, body := splitSegmentSpeaker(seg.Text)
		kind, matched, ok := matchMentionWithBots(body, speaker, profile.ownerNames, profile.watchTerms, rm.botNames)
		if !ok {
			continue
		}
		coolKey := strings.ToLower(matched)
		if prev, exists := rm.lastHit[coolKey]; exists && now.Sub(prev) < cooldown {
			continue
		}
		rm.lastHit[coolKey] = now

		// Coalesce burst mentions while an alert is already collecting its 30 s after-window (S1),
		// unless a direct owner question arrives when the pending item was only a passing/watch hit.
		if rm.pendingID != "" {
			if pidx, exists := rm.idxByID[rm.pendingID]; exists && pidx < len(rm.items) && !rm.items[pidx].AfterReady {
				if kind == recordingwire.MentionOwnerQuestion && rm.items[pidx].Kind != recordingwire.MentionOwnerQuestion {
					rm.items[pidx].Kind = recordingwire.MentionOwnerQuestion
				}
				if !strings.Contains(strings.ToLower(rm.items[pidx].Matched), coolKey) {
					rm.items[pidx].Matched = clipMentionRunes(rm.items[pidx].Matched+", "+matched, 80)
				}
				rm.items[pidx].UpdatedAt = now
				rm.rev++
				continue
			}
			rm.pendingID = ""
		}

		mid := newMentionID()
		before := collectBeforeLines(l.Segments, i, seg.Start-mentionBeforeSec)
		item := recordingwire.LiveMention{
			ID:          mid,
			RecordingID: rec.ID,
			Title:       title,
			Kind:        kind,
			Matched:     matched,
			Speaker:     speaker,
			Text:        body,
			At:          seg.End,
			DetectedAt:  now,
			Before:      before,
			Status:      recordingwire.MentionStatusPending,
			UpdatedAt:   now,
		}
		rm.items = append(rm.items, item)
		if len(rm.items) > mentionMaxStored {
			rm.items = rm.items[len(rm.items)-mentionMaxStored:]
		}
		rm.idxByID = make(map[recordingwire.MentionID]int, len(rm.items))
		for idx, it := range rm.items {
			rm.idxByID[it.ID] = idx
		}
		rm.pendingID = mid
		rm.rev++
		newlyScheduled = append(newlyScheduled, mid)

		recID := id
		mentionID := mid
		rm.timers[mentionID] = s.hostAfter(afterWindow, func() {
			s.finalizeMention(recID, mentionID)
		})
	}
	s.mentions.mu.Unlock()

	if len(newlyScheduled) > 0 {
		s.meetingLiveChanged(id, []string{recordingwire.PartMentions})
	}
}

func (s *Recordings) flushPendingMentions(recID string) {
	s.mentions.mu.Lock()
	rm := s.mentions.byRec[recID]
	if rm == nil || len(rm.timers) == 0 {
		s.mentions.mu.Unlock()
		return
	}
	var ids []recordingwire.MentionID
	for id, stop := range rm.timers {
		if stop != nil {
			stop()
		}
		delete(rm.timers, id)
		ids = append(ids, id)
	}
	s.mentions.mu.Unlock()
	for _, id := range ids {
		s.finalizeMention(recID, id)
	}
}

func (s *Recordings) finalizeMention(recID string, mentionID recordingwire.MentionID) {
	if s == nil || s.h == nil {
		return
	}
	ctx := s.runCtx()
	if ctx.Err() != nil {
		return
	}

	// Grab segment snapshot for the ~30s after window.
	var segs []recordingwire.LiveSegment
	var rec recordingwire.Recording
	if e, err := s.kbGet(ctx); err == nil {
		if l, r, err := writersOf(e).LiveRead(recID); err == nil {
			segs = l.Segments
			rec = r
		}
	}

	s.mentions.mu.Lock()
	if s.mentions.stopped {
		s.mentions.mu.Unlock()
		return
	}
	rm := s.mentions.byRec[recID]
	if rm == nil {
		s.mentions.mu.Unlock()
		return
	}
	delete(rm.timers, mentionID)
	idx, ok := rm.idxByID[mentionID]
	if !ok || idx >= len(rm.items) {
		s.mentions.mu.Unlock()
		return
	}
	item := rm.items[idx]
	if item.AfterReady {
		s.mentions.mu.Unlock()
		return
	}
	item.After = collectAfterLines(segs, item.At, item.At+mentionAfterSec)
	item.AfterReady = true
	now := s.hostNow()
	item.UpdatedAt = now
	if item.Title == "" && rec.ID != "" {
		item.Title = liveMeetingTitle(rec)
	}
	rm.items[idx] = item
	if rm.pendingID == mentionID {
		rm.pendingID = ""
	}
	rm.rev++
	muted := rm.muted
	meetingEnded := rec.ID != "" && (rec.Complete || rec.EndedAt != nil || rec.Stopped())

	// Per-meeting alert rate limit & hard cap (S1): at most 1 push per 2-minute window (a direct
	// owner question may break the window once), capped at defaultMentionMaxPerMeeting per meeting.
	rateLimited := false
	if !muted && !meetingEnded {
		switch {
		case rm.alertsPushed >= defaultMentionMaxPerMeeting:
			rateLimited = true
		case !rm.lastAlertAt.IsZero() && now.Sub(rm.lastAlertAt) < defaultMentionMeetingWindow:
			if item.Kind == recordingwire.MentionOwnerQuestion && !rm.questionBurstUsed {
				rm.questionBurstUsed = true
				rm.alertsPushed++
			} else {
				rateLimited = true
			}
		default:
			rm.lastAlertAt = now
			rm.questionBurstUsed = false
			rm.alertsPushed++
		}
	}
	s.mentions.mu.Unlock()

	s.meetingLiveChanged(recID, []string{recordingwire.PartMentions})
	if muted || meetingEnded || rateLimited {
		s.h.Logf("recording: mention alert suppressed recording=%s mention=%s kind=%s muted=%v ended=%v limited=%v",
			recID, mentionID, item.Kind, muted, meetingEnded, rateLimited)
		return
	}

	s.h.Logf("recording: pushing mention alert recording=%s mention=%s kind=%s", recID, mentionID, item.Kind)
	s.pushMentionAlert(ctx, item)
	s.dispatchMentionHandlers(ctx, rec, item)
}

func (s *Recordings) pushMentionAlert(ctx context.Context, m recordingwire.LiveMention) {
	if s == nil || s.h == nil {
		return
	}
	lang := s.lang(ctx)
	title := m.Title
	if title == "" {
		title = i18n.T(lang, "assistant-meeting.mention_default_title")
	}
	pushTitle := i18n.T(lang, "assistant-meeting.mention_push_title", i18n.Args{"title": title, "matched": m.Matched})
	if m.Kind == recordingwire.MentionOwnerQuestion {
		pushTitle = i18n.T(lang, "assistant-meeting.mention_question_push_title", i18n.Args{"title": title})
	}
	body := formatMentionPushBody(m)
	n := assistantwire.Notification{
		Kind:        assistantwire.NotifyPush,
		Title:       pushTitle,
		Body:        body,
		RecordingID: string(m.RecordingID),
		Link:        "/kb/recordings/" + string(m.RecordingID),
		Level:       assistantwire.LevelP1,
		RelatedKey:  assistantwire.MeetingMentionKeyPrefix + string(m.RecordingID) + ":" + string(m.ID),
	}
	if err := s.h.Notify(ctx, n); err != nil {
		s.h.Logf("recording: mention push failed recording=%s mention=%s", m.RecordingID, m.ID)
	}
}

func formatMentionPushBody(m recordingwire.LiveMention) string {
	var parts []string
	if len(m.Before) > 0 {
		last := m.Before[len(m.Before)-1]
		parts = append(parts, formatMentionLinePlain(last))
	}
	trigger := m.Text
	if m.Speaker != "" {
		trigger = m.Speaker + ": " + m.Text
	}
	parts = append(parts, "▶ "+trigger)
	if len(m.After) > 0 {
		parts = append(parts, formatMentionLinePlain(m.After[0]))
	}
	return clipMentionRunes(strings.Join(parts, "\n"), 320)
}

func formatMentionLinePlain(l recordingwire.MentionLine) string {
	if l.Speaker != "" {
		return l.Speaker + ": " + l.Text
	}
	return l.Text
}

// HandleMentionAction applies an owner reply action (keep_listening, relay, joining) to mentionID in recID.
func (s *Recordings) HandleMentionAction(ctx context.Context, recID string, mentionID recordingwire.MentionID, action recordingwire.MentionAction, text string) (recordingwire.LiveMention, *recordingwire.CaptureRelayResult, error) {
	if !action.Valid() {
		return recordingwire.LiveMention{}, nil, errBadMentionAction
	}
	cleanText := strings.TrimSpace(text)
	if action == recordingwire.MentionActionRelay && cleanText == "" {
		return recordingwire.LiveMention{}, nil, errEmptyRelayText
	}

	s.mentions.mu.Lock()
	rmCheck := s.mentions.byRec[recID]
	_, exists := func() (int, bool) {
		if rmCheck == nil {
			return 0, false
		}
		idx, ok := rmCheck.idxByID[mentionID]
		return idx, ok && idx < len(rmCheck.items)
	}()
	s.mentions.mu.Unlock()
	if !exists {
		return recordingwire.LiveMention{}, nil, errMentionNotFound
	}

	var relayRes *recordingwire.CaptureRelayResult
	if action == recordingwire.MentionActionRelay {
		res, err := s.RelayToMeeting(ctx, recID, mentionID, cleanText)
		if err != nil {
			return recordingwire.LiveMention{}, nil, err
		}
		relayRes = &res
	}

	now := s.hostNow()
	s.mentions.mu.Lock()
	rm := s.recordingMentionsLocked(recID)
	idx, ok := rm.idxByID[mentionID]
	if !ok || idx >= len(rm.items) {
		s.mentions.mu.Unlock()
		return recordingwire.LiveMention{}, relayRes, errMentionNotFound
	}
	updated := rm.items[idx]
	switch action {
	case recordingwire.MentionActionKeepListening:
		updated.Status = recordingwire.MentionStatusKeepListening
	case recordingwire.MentionActionJoining:
		updated.Status = recordingwire.MentionStatusJoining
		rm.muted = true
	case recordingwire.MentionActionRelay:
		if relayRes != nil && relayRes.Delivery != recordingwire.RelayDeliveryFailed {
			updated.Status = recordingwire.MentionStatusRelayed
			updated.RelayedText = cleanText
			updated.RelayDelivery = relayRes.Delivery
		}
	}
	updated.UpdatedAt = now
	rm.items[idx] = updated
	rm.rev++
	s.mentions.mu.Unlock()

	s.meetingLiveChanged(recID, []string{recordingwire.PartMentions})
	s.h.Logf("recording: mention action applied recording=%s mention=%s action=%s", recID, mentionID, action)
	return updated, relayRes, nil
}

// mentionRoutes registers owner-only watch-list, mention-list, mention-action, and relay routes.
func (s *Recordings) mentionRoutes() {
	s.handle("GET /api/v1/recordings/watch-list", func(w http.ResponseWriter, r *http.Request) {
		if !meetingCaller(w, r) {
			return
		}
		p := s.ownerWatchProfile(r.Context())
		terms := p.watchTerms
		if terms == nil {
			terms = []string{}
		}
		aliases := p.ownerAliases
		if aliases == nil {
			aliases = []string{}
		}
		apierr.WriteJSON(w, map[string]any{
			"terms":         terms,
			"owner_name":    p.ownerName,
			"owner_aliases": aliases,
		})
	})
	s.handle("PUT /api/v1/recordings/watch-list", func(w http.ResponseWriter, r *http.Request) {
		if !meetingCaller(w, r) {
			return
		}
		raw, ok := meetingBody(w, r, maxWatchListBody, "16 KB")
		if !ok {
			return
		}
		var in recordingwire.MeetingWatchList
		if err := json.Unmarshal(raw, &in); err != nil {
			apierr.Write(w, http.StatusBadRequest, err)
			return
		}
		wl, err := s.SetWatchList(r.Context(), in.Terms)
		if err != nil {
			apierr.Write(w, http.StatusInternalServerError, err)
			return
		}
		p := s.ownerWatchProfile(r.Context())
		aliases := p.ownerAliases
		if aliases == nil {
			aliases = []string{}
		}
		apierr.WriteJSON(w, map[string]any{
			"terms":         wl.Terms,
			"owner_name":    p.ownerName,
			"owner_aliases": aliases,
		})
	})
	s.handle("GET /api/v1/recordings/{id}/mentions", func(w http.ResponseWriter, r *http.Request) {
		if !meetingCaller(w, r) {
			return
		}
		id := r.PathValue("id")
		items, rev := s.MentionsSnapshot(id)
		apierr.WriteJSON(w, map[string]any{"mentions": items, "rev": rev})
	})
	s.handle("POST /api/v1/recordings/{id}/mentions/{mention_id}/action", func(w http.ResponseWriter, r *http.Request) {
		if !meetingCaller(w, r) {
			return
		}
		raw, ok := meetingBody(w, r, maxMentionActionBody, "16 KB")
		if !ok {
			return
		}
		var in struct {
			Action recordingwire.MentionAction `json:"action"`
			Text   string                      `json:"text,omitempty"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			apierr.Write(w, http.StatusBadRequest, err)
			return
		}
		mention, relayRes, err := s.HandleMentionAction(r.Context(), r.PathValue("id"), recordingwire.MentionID(r.PathValue("mention_id")), in.Action, in.Text)
		if err != nil {
			status := http.StatusBadRequest
			if err == errMentionNotFound {
				status = http.StatusNotFound
			}
			apierr.Write(w, status, err)
			return
		}
		out := map[string]any{"mention": mention}
		if relayRes != nil {
			out["relay"] = relayRes
		}
		apierr.WriteJSON(w, out)
	})
	s.handle("POST /api/v1/recordings/{id}/relay", func(w http.ResponseWriter, r *http.Request) {
		if !meetingCaller(w, r) {
			return
		}
		raw, ok := meetingBody(w, r, maxMentionActionBody, "16 KB")
		if !ok {
			return
		}
		var in struct {
			Text      string                  `json:"text"`
			MentionID recordingwire.MentionID `json:"mention_id,omitempty"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			apierr.Write(w, http.StatusBadRequest, err)
			return
		}
		res, err := s.RelayToMeeting(r.Context(), r.PathValue("id"), in.MentionID, in.Text)
		if err != nil {
			apierr.Write(w, http.StatusBadRequest, err)
			return
		}
		if in.MentionID != "" {
			// Record relay result against the mention without re-relaying.
			s.recordMentionRelayResult(r.PathValue("id"), in.MentionID, strings.TrimSpace(in.Text), res.Delivery)
		}
		apierr.WriteJSON(w, res)
	})
}

func (s *Recordings) recordMentionRelayResult(recID string, mentionID recordingwire.MentionID, text string, delivery recordingwire.RelayDelivery) {
	s.mentions.mu.Lock()
	rm := s.mentions.byRec[recID]
	if rm != nil {
		if idx, ok := rm.idxByID[mentionID]; ok && idx < len(rm.items) {
			rm.items[idx].Status = recordingwire.MentionStatusRelayed
			rm.items[idx].RelayedText = text
			rm.items[idx].RelayDelivery = delivery
			rm.items[idx].UpdatedAt = s.hostNow()
			rm.rev++
		}
	}
	s.mentions.mu.Unlock()
	s.meetingLiveChanged(recID, []string{recordingwire.PartMentions})
}

// --- Pure mention matching helpers ---

func splitSegmentSpeaker(raw string) (speaker, text string) {
	trimmed := strings.TrimSpace(raw)
	if idx := strings.Index(trimmed, ": "); idx > 0 && idx < 48 {
		cand := strings.TrimSpace(trimmed[:idx])
		if cand != "" && !strings.ContainsAny(cand, "\n\r\t") {
			return cand, strings.TrimSpace(trimmed[idx+2:])
		}
	}
	if idx := strings.Index(trimmed, "："); idx > 0 && idx < 48 { // i18n-ignore: transcript speaker separator
		cand := strings.TrimSpace(trimmed[:idx])
		if cand != "" && !strings.ContainsAny(cand, "\n\r\t") {
			return cand, strings.TrimSpace(trimmed[idx+len("："):]) // i18n-ignore: transcript speaker separator
		}
	}
	return "", trimmed
}

func matchMention(text, speaker string, ownerNames, watchTerms []string) (recordingwire.MentionKind, string, bool) {
	return matchMentionWithBots(text, speaker, ownerNames, watchTerms, nil)
}

func matchMentionWithBots(text, speaker string, ownerNames, watchTerms, botNames []string) (recordingwire.MentionKind, string, bool) {
	body := strings.TrimSpace(text)
	if body == "" {
		return "", "", false
	}
	if isSelfOrBotSpeaker(speaker, ownerNames, botNames) {
		return "", "", false
	}
	for _, name := range ownerNames {
		if containsTerm(body, name) {
			if looksLikeOwnerQuestion(body, name) {
				return recordingwire.MentionOwnerQuestion, name, true
			}
			return recordingwire.MentionOwnerName, name, true
		}
	}
	for _, term := range watchTerms {
		if containsTerm(body, term) {
			return recordingwire.MentionWatchTerm, term, true
		}
	}
	return "", "", false
}

func isSelfOrBotSpeaker(speaker string, ownerNames, botNames []string) bool {
	s := strings.ToLower(strings.TrimSpace(speaker))
	if s == "" {
		return false
	}
	if s == "persona" {
		return true
	}
	for _, name := range ownerNames {
		if strings.EqualFold(strings.TrimSpace(name), s) {
			return true
		}
	}
	for _, name := range botNames {
		if strings.EqualFold(strings.TrimSpace(name), s) {
			return true
		}
	}
	return false
}

// isCJKBoundaryAfter returns true when r following a CJK name/term is a grammatical particle, pronoun,
// punctuation, whitespace, or non-Han rune — preventing "王伟" from matching a colleague named "王伟东" (S2).
const cjkBoundaryAfterRunes = "你您我他她的了是在有能可会要就也都还把被跟和对向给请帮说问看觉怎什哪刚已没不吗呢吧啊呀哦嗯总哥姐老同先女" // i18n-ignore: CJK grammatical boundaries after names in transcripts

func isCJKBoundaryAfter(r rune) bool {
	if !unicode.Is(unicode.Han, r) {
		return true
	}
	return strings.ContainsRune(cjkBoundaryAfterRunes, r)
}

// containsTerm matches term case-insensitively with word boundaries for Latin/ASCII terms
// and trailing-rune CJK boundary checks so multi-char Chinese names do not match longer colleague names.
func containsTerm(text, term string) bool {
	needle := strings.ToLower(strings.TrimSpace(term))
	if needle == "" {
		return false
	}
	hay := strings.ToLower(text)
	latin := isLatinTerm(needle)
	singleRune := utf8.RuneCountInString(needle) == 1
	offset := 0
	for {
		idx := strings.Index(hay[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		if !latin && !singleRune {
			if end >= len(hay) {
				return true
			}
			nextRune, _ := utf8.DecodeRuneInString(hay[end:])
			if isCJKBoundaryAfter(nextRune) {
				return true
			}
			offset = start + 1
			continue
		}
		beforeOK := start == 0
		if !beforeOK {
			r, _ := utf8.DecodeLastRuneInString(hay[:start])
			beforeOK = !isTermWordRune(r, latin)
		}
		afterOK := end >= len(hay)
		if !afterOK {
			r, _ := utf8.DecodeRuneInString(hay[end:])
			afterOK = !isTermWordRune(r, latin)
		}
		if beforeOK && afterOK {
			return true
		}
		offset = start + 1
	}
}

func isLatinTerm(s string) bool {
	for _, r := range s {
		if r >= 0x2E80 {
			return false
		}
	}
	return true
}

func isTermWordRune(r rune, latin bool) bool {
	if latin {
		return r < 0x2E80 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_')
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

var ownerQuestionCues = []string{
	"?", "？", // i18n-ignore: spoken question punctuation
	"what do you think", "can you", "could you", "would you", "do you know", "are you", "will you", "your thoughts", "your take",
	"你怎么看", "你觉得", "你能", "你可以", "你那边", "是不是", "有没有", "怎么看", "什么时候", "给个", "能确认", "回答一下", "说一下", // i18n-ignore: spoken question cues in transcripts
	"どう思い", "お願いでき", "いかがですか", "確認でき", // i18n-ignore: spoken question cues in transcripts
}

func looksLikeOwnerQuestion(text, ownerName string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	for _, cue := range ownerQuestionCues {
		if strings.Contains(lower, cue) {
			return true
		}
	}
	// Direct vocative at start ("Alice, please check the quota") counts as addressing the owner directly.
	name := strings.ToLower(strings.TrimSpace(ownerName))
	if strings.HasPrefix(lower, name) {
		rest := lower[len(name):]
		if rest != "" {
			r, _ := utf8.DecodeRuneInString(rest)
			if strings.ContainsRune(",，、:：!！?？", r) { // i18n-ignore: punctuation in transcripts
				return true
			}
		}
	}
	return false
}

func collectBeforeLines(segs []recordingwire.LiveSegment, hitIdx int, minStart float64) []recordingwire.MentionLine {
	var out []recordingwire.MentionLine
	totalRunes := 0
	for i := hitIdx - 1; i >= 0 && len(out) < mentionExcerptMaxLines; i-- {
		seg := segs[i]
		if seg.End < minStart && seg.Start < minStart {
			break
		}
		speaker, body := splitSegmentSpeaker(seg.Text)
		if body == "" {
			continue
		}
		if totalRunes+utf8.RuneCountInString(body) > mentionExcerptMaxRunes && len(out) > 0 {
			break
		}
		totalRunes += utf8.RuneCountInString(body)
		out = append(out, recordingwire.MentionLine{Start: seg.Start, End: seg.End, Speaker: speaker, Text: body})
	}
	slices.Reverse(out)
	return out
}

func collectAfterLines(segs []recordingwire.LiveSegment, afterAt, maxStart float64) []recordingwire.MentionLine {
	var out []recordingwire.MentionLine
	totalRunes := 0
	for _, seg := range segs {
		if seg.Start <= afterAt && seg.End <= afterAt {
			continue
		}
		if seg.Start > maxStart {
			break
		}
		speaker, body := splitSegmentSpeaker(seg.Text)
		if body == "" {
			continue
		}
		if totalRunes+utf8.RuneCountInString(body) > mentionExcerptMaxRunes && len(out) > 0 {
			break
		}
		totalRunes += utf8.RuneCountInString(body)
		out = append(out, recordingwire.MentionLine{Start: seg.Start, End: seg.End, Speaker: speaker, Text: body})
		if len(out) >= mentionExcerptMaxLines {
			break
		}
	}
	return out
}

func liveMeetingTitle(rec recordingwire.Recording) string {
	for _, cand := range []string{rec.Renamed, rec.Title, rec.AITitle} {
		if t := strings.TrimSpace(cand); t != "" {
			return t
		}
	}
	if rec.Calendar != nil {
		if t := strings.TrimSpace(rec.Calendar.Title); t != "" {
			return t
		}
	}
	return ""
}

func newMentionID() recordingwire.MentionID {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return recordingwire.MentionID("mnt-" + hex.EncodeToString(b[:]))
}

func clipMentionRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max-1]) + "…"
}
