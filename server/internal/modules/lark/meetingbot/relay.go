package meetingbot

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

const (
	defaultRelaySilenceGap       = 1200 * time.Millisecond
	defaultRelayMaxGapWait       = 8 * time.Second
	defaultRelayPollStep         = 100 * time.Millisecond
	defaultRelayMaxSpeakDuration = 10 * time.Second
	// relayTotalBudget covers TTS synthesis + max silence-gap wait + 10 s playback + chat fallback timeout.
	relayTotalBudget = 45 * time.Second

	// Downlink PCM energy VAD thresholds matching voice/gate.go.
	relayVoiceRMS     = 300.0
	relayFloorMargin  = 2.0
	relayFloorSeconds = 6
)

// voiceSpeaker is optionally implemented by MeetingHost (or test fakes) to synthesize one-shot
// PCM16LE speech. When absent, meetingbot uses its existing DialVoice WebSocket with mode:"speak".
type voiceSpeaker interface {
	VoiceSpeak(ctx context.Context, text, lang string) (pcm []byte, sampleRate int, err error)
}

// ownerAliasHost is optionally implemented by MeetingHost (extmgr larkMeetingHost) to supply the owner's
// name and aliases for continuous voice calls.
type ownerAliasHost interface {
	OwnerAliases(ctx context.Context) (ownerName string, aliases []string)
}

// meetingProvenanceHost is optionally implemented by MeetingHost to persist message IDs of bot messages
// carrying meeting-derived text so quotes and forwards recognize them by ID across restarts.
type meetingProvenanceHost interface {
	RecordMeetingMessage(ctx context.Context, msgID, kind, recID, mentionID string)
}

func (s *Service) recordMeetingMessage(ctx context.Context, msgID, kind, recID, mentionID string) {
	if s == nil || s.host == nil || strings.TrimSpace(msgID) == "" {
		return
	}
	if ph, ok := s.host.(meetingProvenanceHost); ok {
		ph.RecordMeetingMessage(ctx, msgID, kind, recID, mentionID)
	}
}

// mentionActionSyncer is optionally implemented by recordingwire.Capture (recording capturePort) so Feishu
// card/DM mention actions keep the recording module's live mention state in sync.
type mentionActionSyncer interface {
	SyncMentionStatus(recID string, mentionID recordingwire.MentionID, action recordingwire.MentionAction, text string, delivery recordingwire.RelayDelivery)
}

// botNameSetter is optionally implemented by recordingwire.Capture (recording capturePort) so the bot's
// own display name in the meeting is ignored by mention detection (nit 13).
type botNameSetter interface {
	SetBotDisplayNames(recID string, names []string)
}

type relayConfig struct {
	silenceGap  time.Duration
	maxGapWait  time.Duration
	pollStep    time.Duration
	maxSpeakDur time.Duration
	paceAudio   bool // false only in unit tests that want instant uplink writes
}

type mentionCardRecord struct {
	msgID   string
	mention recordingwire.LiveMention
	owner   string
}

// SetRelayTimings overrides relay silence-gap wait, max gap wait, poll step, and max spoken duration (for tests).
func (s *Service) SetRelayTimings(silenceGap, maxGapWait, pollStep, maxSpeakDur time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if silenceGap > 0 {
		s.relayCfg.silenceGap = silenceGap
	}
	if maxGapWait > 0 {
		s.relayCfg.maxGapWait = maxGapWait
	}
	if pollStep > 0 {
		s.relayCfg.pollStep = pollStep
	}
	if maxSpeakDur > 0 {
		s.relayCfg.maxSpeakDur = maxSpeakDur
	}
	s.mu.Unlock()
}

// SetRelayPacing toggles real-time 20 ms uplink pacing during relay audio streaming (tests disable it for speed).
func (s *Service) SetRelayPacing(pace bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.relayCfg.paceAudio = pace
	s.relayCfgSet = true
	s.mu.Unlock()
}

func (s *Service) relayTimings() relayConfig {
	s.mu.Lock()
	cfg := s.relayCfg
	paceSet := s.relayCfgSet
	s.mu.Unlock()
	if cfg.silenceGap <= 0 {
		cfg.silenceGap = defaultRelaySilenceGap
	}
	if cfg.maxGapWait <= 0 {
		cfg.maxGapWait = defaultRelayMaxGapWait
	}
	if cfg.pollStep <= 0 {
		cfg.pollStep = defaultRelayPollStep
	}
	if cfg.maxSpeakDur <= 0 {
		cfg.maxSpeakDur = defaultRelayMaxSpeakDuration
	}
	if !paceSet {
		cfg.paceAudio = true
	}
	return cfg
}

// relayBaseCtx returns the service-owned base context (derived from s.runCtx when started, else Background)
// so relays and chat fallbacks are never killed mid-flight by Feishu's 2.5 s card callback deadline.
func (s *Service) relayBaseCtx() (context.Context, bool) {
	s.mu.Lock()
	rctx := s.runCtx
	s.mu.Unlock()
	if rctx != nil {
		return rctx, true
	}
	return context.Background(), false
}

// roomActivity tracks recent room speech energy from downlink 16 kHz mono PCM16LE frames so relay speech
// can wait for a silence gap in both listener and participant modes.
type roomActivity struct {
	mu          sync.Mutex
	sawPCM      bool
	lastVoiceAt time.Time
	floorSec    int64
	floorRing   [relayFloorSeconds]float64
	floorHave   int
	curMin      float64
	hasCur      bool
}

func (a *roomActivity) observePCM(pcm []byte, now time.Time) {
	if len(pcm) < 2 {
		return
	}
	ms := pcmMeanSquare(pcm)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sawPCM = true
	sec := now.Unix()
	if !a.hasCur || sec != a.floorSec {
		if a.hasCur {
			a.floorRing[a.floorHave%relayFloorSeconds] = a.curMin
			a.floorHave++
		}
		a.floorSec = sec
		a.curMin = ms
		a.hasCur = true
	} else if ms < a.curMin {
		a.curMin = ms
	}
	floor := a.noiseFloorLocked()
	if ms > relayVoiceRMS*relayVoiceRMS && ms > relayFloorMargin*relayFloorMargin*floor {
		a.lastVoiceAt = now
	}
}

func (a *roomActivity) noiseFloorLocked() float64 {
	n := min(a.floorHave, relayFloorSeconds)
	if n == 0 {
		return 0
	}
	best := a.floorRing[0]
	for i := 1; i < n; i++ {
		if a.floorRing[i] < best {
			best = a.floorRing[i]
		}
	}
	return best
}

func (a *roomActivity) silentFor(now, fallbackSpeechAt time.Time) time.Duration {
	a.mu.Lock()
	saw := a.sawPCM
	lastVoice := a.lastVoiceAt
	a.mu.Unlock()
	if saw {
		if lastVoice.IsZero() {
			return time.Hour
		}
		return max(now.Sub(lastVoice), 0)
	}
	if fallbackSpeechAt.IsZero() {
		return time.Hour
	}
	return max(now.Sub(fallbackSpeechAt), 0)
}

func pcmMeanSquare(b []byte) float64 {
	n := len(b) / 2
	if n == 0 {
		return 0
	}
	var sum float64
	for i := 0; i+1 < len(b); i += 2 {
		v := float64(int16(binary.LittleEndian.Uint16(b[i : i+2])))
		sum += v * v
	}
	return sum / float64(n)
}

func pcmDuration(pcm []byte, sampleRate int) time.Duration {
	if sampleRate <= 0 || len(pcm) < 2 {
		return 0
	}
	samples := int64(len(pcm) / 2)
	return time.Duration(samples * int64(time.Second) / int64(sampleRate))
}

func (sess *session) observeDownlinkPCM(pcm []byte) {
	if sess == nil || sess.svc == nil {
		return
	}
	sess.activity.observePCM(pcm, sess.svc.clock().UTC())
}

func (sess *session) waitForSilenceGap(ctx context.Context, gap, maxWait, step time.Duration) (bool, time.Duration) {
	started := sess.svc.clock().UTC()
	deadline := started.Add(maxWait)
	for {
		now := sess.svc.clock().UTC()
		sess.mu.Lock()
		lastSpeech := sess.lastSpeechAt
		sess.mu.Unlock()
		if sess.activity.silentFor(now, lastSpeech) >= gap {
			return true, now.Sub(started)
		}
		if !now.Before(deadline) {
			return false, now.Sub(started)
		}
		wait := step
		if rem := deadline.Sub(now); rem < wait {
			wait = rem
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, sess.svc.clock().UTC().Sub(started)
		case <-timer.C:
		}
	}
}

func (s *Service) onlyActiveSession() (*session, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := len(s.byMeetingID)
	if count != 1 {
		return nil, count
	}
	for _, sess := range s.byMeetingID {
		return sess, 1
	}
	return nil, 0
}

func formatRelayText(lang i18n.Lang, ownerName, text string) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	owner := strings.TrimSpace(ownerName)
	if owner == "" {
		return i18n.T(lang, "botcard-meeting.relay_frame_unnamed", i18n.Args{"text": clean})
	}
	return i18n.T(lang, "botcard-meeting.relay_frame_named", i18n.Args{"owner": owner, "text": clean})
}

func (sess *session) postMeetingChat(ctx context.Context, text, uuid string) error {
	mc, ok := sess.client.(meetingMessageClient)
	if !ok {
		return errors.New("meeting chat write unavailable")
	}
	sess.mu.Lock()
	meetingID := sess.meetingID
	sess.mu.Unlock()
	if meetingID == "" {
		return errors.New("meeting id unavailable")
	}
	// Always give the chat fallback its own fresh timeout derived from the service context so a
	// short or expired caller deadline never aborts fallback delivery.
	baseCtx, _ := sess.svc.relayBaseCtx()
	cctx, cancel := context.WithTimeout(baseCtx, meetingCallTimeout)
	defer cancel()
	return mc.BotMessage(cctx, meetingID, text, uuid)
}

// RelayMessage executes an owner-directed relay into an active Feishu meeting: frames text as relaying
// for the owner, serializes concurrent relays before waiting for a silence gap, speaks within <=10 s
// when audio uplink and TTS are available, and falls back to meeting chat only BEFORE SpeakStart.
// Once SpeakStart is emitted, a mid-stream failure reports RelayReasonPartialSpeech without reposting to chat.
func (s *Service) RelayMessage(ctx context.Context, req recordingwire.CaptureRelayRequest) (recordingwire.CaptureRelayResult, bool, error) {
	sess := s.sessionByRecordingID(string(req.RecordingID))
	if sess == nil {
		return recordingwire.CaptureRelayResult{}, false, nil
	}
	lang := i18n.En
	if s.host != nil {
		lang = s.host.UserLang()
	}
	ownerName := strings.TrimSpace(req.OwnerName)
	if ownerName == "" {
		if oh, ok := s.host.(ownerAliasHost); ok {
			ownerName, _ = oh.OwnerAliases(ctx)
		}
	}
	framed := formatRelayText(lang, ownerName, req.Text)
	cfg := s.relayTimings()
	chatUUID := "relay-" + string(req.RelayID)
	if len(chatUUID) > 50 {
		chatUUID = chatUUID[:50]
	}

	fallbackChat := func(reason recordingwire.RelayReason, waited time.Duration) (recordingwire.CaptureRelayResult, bool, error) {
		if err := sess.postMeetingChat(ctx, framed, chatUUID); err != nil {
			s.logf("meetingbot: relay chat fallback failed recording=%s relay=%s reason=%s", req.RecordingID, req.RelayID, reason)
			return recordingwire.CaptureRelayResult{
				RelayID:    req.RelayID,
				Delivery:   recordingwire.RelayDeliveryFailed,
				Reason:     recordingwire.RelayReasonChatUnavailable,
				FramedText: framed,
				WaitedMS:   waited.Milliseconds(),
			}, true, nil
		}
		s.logf("meetingbot: relay posted to chat recording=%s relay=%s reason=%s waited_ms=%d", req.RecordingID, req.RelayID, reason, waited.Milliseconds())
		return recordingwire.CaptureRelayResult{
			RelayID:    req.RelayID,
			Delivery:   recordingwire.RelayDeliveryChat,
			Reason:     reason,
			FramedText: framed,
			WaitedMS:   waited.Milliseconds(),
		}, true, nil
	}

	up := sess.currentAudioUplink()
	if up == nil || !up.SupportsSpeak() || sess.speakUnavailable() == recordingwire.SpeakRealtimeRefused {
		return fallbackChat(recordingwire.RelayReasonNoAudioPermission, 0)
	}
	pcm, rate, err := s.synthesizeRelaySpeech(ctx, framed, string(lang), cfg.maxSpeakDur)
	if err != nil || len(pcm) < 2 || rate <= 0 {
		return fallbackChat(recordingwire.RelayReasonTTSUnavailable, 0)
	}
	dur := pcmDuration(pcm, rate)
	if dur > cfg.maxSpeakDur {
		return fallbackChat(recordingwire.RelayReasonTooLongForVoice, 0)
	}

	// Serialize concurrent relays BEFORE waiting for a silence gap so a second relay re-checks silence
	// after the first finishes (nit 2). Uses a 1-buffered channel so queued relays honor ctx cancellation.
	releaseSpeak, acquired := sess.acquireRelaySpeak(ctx)
	if !acquired {
		return recordingwire.CaptureRelayResult{}, true, ctx.Err()
	}
	defer releaseSpeak()

	gapOK, waited := sess.waitForSilenceGap(ctx, cfg.silenceGap, cfg.maxGapWait, cfg.pollStep)
	if !gapOK {
		return fallbackChat(recordingwire.RelayReasonNoSilenceGap, waited)
	}

	// Re-check uplink right before speaking in case audio dropped while waiting for a gap.
	up = sess.currentAudioUplink()
	if up == nil || !up.SupportsSpeak() || sess.speakUnavailable() == recordingwire.SpeakRealtimeRefused {
		return fallbackChat(recordingwire.RelayReasonNoAudioPermission, waited)
	}

	started, serr := sess.speakRelayPCMLocked(ctx, up, string(req.RelayID), framed, pcm, rate, cfg.maxSpeakDur, cfg.paceAudio)
	if serr != nil {
		if started {
			// SpeakStart already went out: never repost the full text to chat; report honest partial failure (M2).
			s.logf("meetingbot: relay partial speech failed recording=%s relay=%s waited_ms=%d", req.RecordingID, req.RelayID, waited.Milliseconds())
			return recordingwire.CaptureRelayResult{
				RelayID:    req.RelayID,
				Delivery:   recordingwire.RelayDeliveryFailed,
				Reason:     recordingwire.RelayReasonPartialSpeech,
				FramedText: framed,
				WaitedMS:   waited.Milliseconds(),
			}, true, nil
		}
		return fallbackChat(recordingwire.RelayReasonNoAudioPermission, waited)
	}
	s.logf("meetingbot: relay spoken recording=%s relay=%s dur_ms=%d waited_ms=%d", req.RecordingID, req.RelayID, dur.Milliseconds(), waited.Milliseconds())
	return recordingwire.CaptureRelayResult{
		RelayID:    req.RelayID,
		Delivery:   recordingwire.RelayDeliverySpoken,
		Reason:     recordingwire.RelayReasonNone,
		FramedText: framed,
		WaitedMS:   waited.Milliseconds(),
	}, true, nil
}

func (s *Service) synthesizeRelaySpeech(ctx context.Context, text, lang string, maxDur time.Duration) ([]byte, int, error) {
	if s == nil || s.host == nil {
		return nil, 0, errors.New("no host")
	}
	if speaker, ok := s.host.(voiceSpeaker); ok {
		return speaker.VoiceSpeak(ctx, text, lang)
	}
	dialCtx, cancel := context.WithTimeout(ctx, meetingCallTimeout)
	conn, err := s.host.DialVoice(dialCtx)
	cancel()
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()

	startRaw, err := json.Marshal(struct {
		Type     string `json:"type"`
		Protocol int    `json:"protocol"`
		Mode     string `json:"mode"`
		Text     string `json:"text"`
		Lang     string `json:"lang,omitempty"`
	}{Type: "start", Protocol: voiceProtocolVersion, Mode: "speak", Text: text, Lang: lang})
	if err != nil {
		return nil, 0, err
	}
	wctx, wcancel := context.WithTimeout(ctx, voiceWriteTimeout)
	err = conn.WriteText(wctx, startRaw)
	wcancel()
	if err != nil {
		return nil, 0, err
	}

	rate := defaultUplinkSampleRate
	var pcm []byte
	// Stop reading once audio exceeds maxDur + 1 s so oversized synthesis fails fast to chat fallback.
	maxReadBytes := int(int64(rate) * int64(maxDur+time.Second) / int64(time.Second) * 2)
	for {
		isBin, raw, err := conn.Read(ctx)
		if err != nil {
			if len(pcm) >= 2 {
				return pcm, rate, nil
			}
			return nil, 0, err
		}
		if isBin {
			pcm = append(pcm, raw...)
			if maxReadBytes > 0 && len(pcm) > maxReadBytes {
				return pcm, rate, nil
			}
			continue
		}
		var frame voiceServerFrame
		if json.Unmarshal(raw, &frame) != nil {
			continue
		}
		switch frame.Type {
		case "ready":
			if frame.OutputRate > 0 {
				rate = frame.OutputRate
				maxReadBytes = int(int64(rate) * int64(maxDur+time.Second) / int64(time.Second) * 2)
			}
		case "reply":
			if frame.State == "end" {
				return pcm, rate, nil
			}
		case "error":
			if frame.Fatal {
				return nil, 0, fmt.Errorf("voice speak %s: %s", frame.Code, frame.Message)
			}
		}
	}
}

func (s *session) acquireRelaySpeak(ctx context.Context) (func(), bool) {
	s.mu.Lock()
	ch := s.relaySpeakSem
	if ch == nil {
		ch = make(chan struct{}, 1)
		s.relaySpeakSem = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, true
	case <-ctx.Done():
		return nil, false
	}
}

// speakRelayPCMLocked streams pcm to audioUplink while the session relay speak slot is held.
// started is true once SpeakStart has succeeded so callers never fall back to chat mid-utterance.
func (sess *session) speakRelayPCMLocked(ctx context.Context, up *audioUplink, relayID, text string, pcm []byte, sampleRate int, maxDur time.Duration, pace bool) (started bool, err error) {
	maxBytes := int(int64(sampleRate) * int64(maxDur) / int64(time.Second) * 2)
	if maxBytes > 0 && len(pcm) > maxBytes {
		pcm = pcm[:maxBytes-(maxBytes%2)]
	}
	uttID := "relay-" + relayID
	sctx, scancel := context.WithTimeout(ctx, voiceWriteTimeout)
	err = up.SpeakStart(sctx, uttID, sampleRate, text)
	scancel()
	if err != nil {
		return false, err
	}
	started = true

	frameBytes := (sampleRate * defaultUplinkFrameMs / 1000) * 2
	if frameBytes < 2 {
		frameBytes = 960
	}
	for off := 0; off < len(pcm); off += frameBytes {
		end := min(off+frameBytes, len(pcm))
		actx, acancel := context.WithTimeout(ctx, voiceWriteTimeout)
		werr := up.WriteAudio(actx, pcm[off:end])
		acancel()
		if werr != nil {
			cctx, ccancel := context.WithTimeout(context.Background(), voiceClearTimeout)
			_ = up.Clear(cctx, uttID, "")
			ccancel()
			return true, werr
		}
		if pace && end < len(pcm) {
			t := time.NewTimer(time.Duration(defaultUplinkFrameMs) * time.Millisecond)
			select {
			case <-ctx.Done():
				t.Stop()
				cctx, ccancel := context.WithTimeout(context.Background(), voiceClearTimeout)
				_ = up.Clear(cctx, uttID, "")
				ccancel()
				return true, ctx.Err()
			case <-t.C:
			}
		}
	}
	ectx, ecancel := context.WithTimeout(ctx, voiceClearTimeout)
	_ = up.SpeakEnd(ectx, uttID, text)
	ecancel()
	return true, nil
}

// OnMentionAlert delivers a finalized live mention alert to the owner as a Feishu DM interactive card.
func (s *Service) OnMentionAlert(ctx context.Context, mention recordingwire.LiveMention) {
	if s == nil || s.host == nil {
		return
	}
	sess := s.sessionByRecordingID(string(mention.RecordingID))
	if sess == nil {
		return
	}
	lang := s.host.UserLang()
	card := botcard.BuildMeetingMentionCard(lang, mention, s.host.WebBase())
	cardJSON := s.host.DecorateOwnerCard(ctx, card.JSON())
	owner, admit := sess.cardOwner()
	client, ownerOpenID, _, ok := s.toOwner(owner, admit)
	if !ok || client == nil || ownerOpenID == "" {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, cardCallTimeout)
	defer cancel()
	uuid := "mnt-" + string(mention.ID)
	if len(uuid) > 50 {
		uuid = uuid[:50]
	}
	msgID, _, err := client.SendUser(sendCtx, ownerOpenID, botcard.TypeInteractive, cardJSON, uuid)
	if err != nil {
		s.logf("meetingbot: mention card send failed recording=%s mention=%s: %s", mention.RecordingID, mention.ID, errCategory(err))
		return
	}
	s.recordMeetingMessage(sendCtx, msgID, botcard.MeetingMessageKindMentionAlert, string(mention.RecordingID), string(mention.ID))
	s.mu.Lock()
	if s.mentionCardsByMsg == nil {
		s.mentionCardsByMsg = map[string]*mentionCardRecord{}
	}
	if s.mentionCardsByID == nil {
		s.mentionCardsByID = map[recordingwire.MentionID]*mentionCardRecord{}
	}
	rec := &mentionCardRecord{msgID: msgID, mention: mention, owner: owner}
	if msgID != "" {
		s.mentionCardsByMsg[msgID] = rec
	}
	s.mentionCardsByID[mention.ID] = rec
	s.mu.Unlock()
	s.logf("meetingbot: mention card sent recording=%s mention=%s", mention.RecordingID, mention.ID)
}

func (s *Service) finishMentionCardAction(
	ctx context.Context,
	recID string,
	mentionID recordingwire.MentionID,
	action recordingwire.MentionAction,
	cleanText string,
	delivery recordingwire.RelayDelivery,
	toastMsg string,
	updateRemoteCard bool,
) *botcard.CardResponse {
	lang := s.host.UserLang()
	if syncer, ok := s.host.Capture().(mentionActionSyncer); ok {
		syncer.SyncMentionStatus(recID, mentionID, action, cleanText, delivery)
	}

	var updatedCard *botcard.Card
	var msgID string
	var cardOwner string
	s.mu.Lock()
	if rec := s.mentionCardsByID[mentionID]; rec != nil {
		switch action {
		case recordingwire.MentionActionKeepListening:
			rec.mention.Status = recordingwire.MentionStatusKeepListening
		case recordingwire.MentionActionJoining:
			rec.mention.Status = recordingwire.MentionStatusJoining
		case recordingwire.MentionActionRelay:
			if delivery != recordingwire.RelayDeliveryFailed {
				rec.mention.Status = recordingwire.MentionStatusRelayed
				rec.mention.RelayedText = cleanText
				rec.mention.RelayDelivery = delivery
			}
		}
		updatedCard = botcard.BuildMeetingMentionCard(lang, rec.mention, s.host.WebBase())
		msgID = rec.msgID
		cardOwner = rec.owner
	}
	resp := &botcard.CardResponse{
		Toast: &botcard.Toast{Type: "success", Content: toastMsg},
	}
	if delivery == recordingwire.RelayDeliveryFailed {
		resp.Toast.Type = "error"
	}
	if updatedCard != nil {
		resp.Card = updatedCard.Raw()
	}
	if mentionID != "" {
		key := mentionActionKey(recID, mentionID, action, cleanText)
		rkey := mentionRelayedKey(recID, mentionID)
		if action == recordingwire.MentionActionRelay {
			delete(s.mentionInFlightText, rkey)
		}
		if delivery == recordingwire.RelayDeliveryFailed {
			delete(s.mentionActionResults, key)
		} else {
			if s.mentionActionResults == nil {
				s.mentionActionResults = map[string]*botcard.CardResponse{}
			}
			s.mentionActionResults[key] = resp
			if action == recordingwire.MentionActionRelay && cleanText != "" {
				if s.mentionRelayedText == nil {
					s.mentionRelayedText = map[string]string{}
				}
				s.mentionRelayedText[rkey] = cleanText
			}
		}
	}
	s.mu.Unlock()

	if updateRemoteCard {
		owner, admit := cardOwner, (func() bool)(nil)
		if sess := s.sessionByRecordingID(recID); sess != nil {
			owner, admit = sess.cardOwner()
		}
		if msgID != "" && updatedCard != nil {
			uctx, ucancel := context.WithTimeout(ctx, cardCallTimeout)
			decorated := s.host.DecorateOwnerCard(uctx, updatedCard.JSON())
			if client, _, _, ok := s.toOwner(owner, admit); ok && client != nil {
				_ = client.UpdateCard(uctx, msgID, decorated)
			}
			ucancel()
		}
		if strings.TrimSpace(toastMsg) != "" {
			if client, ownerOpenID, _, ok := s.toOwner(owner, admit); ok && client != nil && ownerOpenID != "" {
				nctx, ncancel := context.WithTimeout(ctx, cardCallTimeout)
				uuid := fmt.Sprintf("rlyres-%s-%s", mentionID, action)
				if len(uuid) > 50 {
					uuid = uuid[:50]
				}
				_, _, _ = client.SendUser(nctx, ownerOpenID, botcard.TypeText, botcard.TextContent(toastMsg), uuid)
				ncancel()
			}
		}
	}
	return resp
}

func normalizeRelayActionText(text string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
}

func mentionRelayedKey(recID string, mentionID recordingwire.MentionID) string {
	return recID + "|" + string(mentionID)
}

func mentionActionKey(recID string, mentionID recordingwire.MentionID, action recordingwire.MentionAction, text string) string {
	if action != recordingwire.MentionActionRelay {
		return recID + "|" + string(mentionID) + "|" + string(action)
	}
	norm := normalizeRelayActionText(text)
	if norm == "" {
		return recID + "|" + string(mentionID) + "|" + string(action)
	}
	sum := sha256.Sum256([]byte(norm))
	return recID + "|" + string(mentionID) + "|" + string(action) + "|" + hex.EncodeToString(sum[:8])
}

// clearMentionStateForRecordingLocked removes cached mention cards and relay idempotency entries
// belonging to recID once its meeting session ends (s.mu must be held).
func (s *Service) clearMentionStateForRecordingLocked(recID string) {
	if recID == "" {
		return
	}
	for id, rec := range s.mentionCardsByID {
		if rec != nil && string(rec.mention.RecordingID) == recID {
			if rec.msgID != "" {
				delete(s.mentionCardsByMsg, rec.msgID)
			}
			delete(s.mentionCardsByID, id)
		}
	}
	for msgID, rec := range s.mentionCardsByMsg {
		if rec != nil && string(rec.mention.RecordingID) == recID {
			delete(s.mentionCardsByMsg, msgID)
		}
	}
	prefix := recID + "|"
	for k := range s.mentionActionResults {
		if strings.HasPrefix(k, prefix) {
			delete(s.mentionActionResults, k)
		}
	}
	for k := range s.mentionRelayedText {
		if strings.HasPrefix(k, prefix) {
			delete(s.mentionRelayedText, k)
		}
	}
	for k := range s.mentionInFlightText {
		if strings.HasPrefix(k, prefix) {
			delete(s.mentionInFlightText, k)
		}
	}
}

// HandleMentionCardAction handles Feishu card button/form callbacks on a live meeting mention card.
// Actions are idempotent per (recID, mentionID, action, normalized text hash) for in-progress and
// completed actions; failed attempts are never cached so the owner can retry. Relay runs on a detached
// 45 s service context (asynchronously when the service is running so Feishu's 2.5 s callback returns immediately).
func (s *Service) HandleMentionCardAction(ctx context.Context, recID, rawMentionID, rawAction, text string) (*botcard.CardResponse, error) {
	if s == nil || s.host == nil {
		return nil, nil
	}
	mentionID := recordingwire.MentionID(strings.TrimSpace(rawMentionID))
	action := recordingwire.MentionAction(strings.TrimSpace(rawAction))
	lang := s.host.UserLang()
	if !action.Valid() {
		return nil, errors.New("unsupported mention action")
	}
	cleanText := strings.TrimSpace(text)
	if action == recordingwire.MentionActionRelay && cleanText == "" {
		return &botcard.CardResponse{
			Toast: &botcard.Toast{Type: "warning", Content: i18n.T(lang, "botcard-meeting.mention_toast_relay_empty")},
		}, nil
	}

	// Idempotency: repeated presses or Feishu callback replays for the same (recID, mentionID, action, text)
	// return the cached in-progress or completed result without executing a second relay.
	// Failed attempts are evicted so retries run fresh; a different sentence for an already-relayed
	// mention is answered explicitly instead of silently returning the first sentence's result.
	key := mentionActionKey(recID, mentionID, action, cleanText)
	rkey := mentionRelayedKey(recID, mentionID)
	if mentionID != "" {
		s.mu.Lock()
		if prev, exists := s.mentionActionResults[key]; exists {
			s.mu.Unlock()
			return prev, nil
		}
		if action == recordingwire.MentionActionRelay {
			prevText, already := s.mentionRelayedText[rkey]
			warnKey := "botcard-meeting.relay_already_different_text"
			if !already {
				prevText, already = s.mentionInFlightText[rkey]
				warnKey = "botcard-meeting.relay_in_progress_different_text"
			}
			if already && normalizeRelayActionText(prevText) != normalizeRelayActionText(cleanText) {
				s.mu.Unlock()
				return &botcard.CardResponse{
					Toast: &botcard.Toast{
						Type: "warning",
						Content: i18n.T(lang, warnKey, i18n.Args{
							"prev": prevText,
							"next": cleanText,
						}),
					},
				}, nil
			}
			if s.mentionInFlightText == nil {
				s.mentionInFlightText = map[string]string{}
			}
			s.mentionInFlightText[rkey] = cleanText
		}
		if s.mentionActionResults == nil {
			s.mentionActionResults = map[string]*botcard.CardResponse{}
		}
		inProgress := &botcard.CardResponse{
			Toast: &botcard.Toast{Type: "info", Content: i18n.T(lang, "botcard-meeting.relay_in_progress")},
		}
		s.mentionActionResults[key] = inProgress
		s.mu.Unlock()
	}

	switch action {
	case recordingwire.MentionActionKeepListening:
		return s.finishMentionCardAction(ctx, recID, mentionID, action, "", "", i18n.T(lang, "botcard-meeting.mention_toast_keep"), false), nil
	case recordingwire.MentionActionJoining:
		return s.finishMentionCardAction(ctx, recID, mentionID, action, "", "", i18n.T(lang, "botcard-meeting.mention_toast_joining"), false), nil
	case recordingwire.MentionActionRelay:
		baseCtx, hasRunCtx := s.relayBaseCtx()
		req := recordingwire.CaptureRelayRequest{
			RecordingID: recordingwire.ID(recID),
			RelayID:     recordingwire.RelayID("card-" + string(mentionID)),
			MentionID:   mentionID,
			Text:        cleanText,
		}
		if req.RelayID == "card-" {
			req.RelayID = recordingwire.RelayID(fmt.Sprintf("card-%d", s.clock().UTC().UnixNano()))
		}
		evictKey := func() {
			if mentionID == "" {
				return
			}
			s.mu.Lock()
			delete(s.mentionActionResults, key)
			delete(s.mentionInFlightText, rkey)
			s.mu.Unlock()
		}
		runRelay := func(updateRemote bool) (*botcard.CardResponse, error) {
			rctx, cancel := context.WithTimeout(baseCtx, relayTotalBudget)
			defer cancel()
			res, ok, err := s.RelayMessage(rctx, req)
			if err != nil {
				evictKey()
				return nil, err
			}
			if !ok {
				evictKey()
				return &botcard.CardResponse{
					Toast: &botcard.Toast{Type: "error", Content: i18n.T(lang, "botcard-meeting.relay_failed_no_meeting")},
				}, nil
			}
			toastMsg := formatRelayOwnerFeedback(lang, res, cleanText)
			return s.finishMentionCardAction(rctx, recID, mentionID, action, cleanText, res.Delivery, toastMsg, updateRemote), nil
		}
		if hasRunCtx {
			// Live service: return within Feishu's 2.5 s callback limit and update card + DM asynchronously.
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				_, _ = runRelay(true)
			}()
			return &botcard.CardResponse{
				Toast: &botcard.Toast{Type: "info", Content: i18n.T(lang, "botcard-meeting.relay_in_progress")},
			}, nil
		}
		return runRelay(false)
	}
	return nil, errors.New("unsupported mention action")
}

// HandleOwnerProxyDM intercepts owner Feishu DMs that explicitly reply to a mention alert card or
// send an unambiguous relay command ("in the meeting say: ...", "answer for me: ..."). Free-form
// questions or ambiguous text return handled=false so they go privately to the assistant (S4, S5).
func (s *Service) HandleOwnerProxyDM(ctx context.Context, parentMessageID, rawText string) (string, bool) {
	if s == nil || s.host == nil {
		return "", false
	}
	text := strings.TrimSpace(rawText)
	if text == "" {
		return "", false
	}
	lang := s.host.UserLang()

	// 1. Reply to a mention alert card: only explicit quick replies or unambiguous relay prefixes
	// trigger a meeting action; other text (e.g. questions for the assistant) returns handled=false (S4).
	if parentMessageID != "" {
		s.mu.Lock()
		rec := s.mentionCardsByMsg[parentMessageID]
		var recID string
		var mid recordingwire.MentionID
		if rec != nil {
			recID = string(rec.mention.RecordingID)
			mid = rec.mention.ID
		}
		s.mu.Unlock()
		if rec != nil {
			action, payload, ok := parseMentionDMReply(text)
			if !ok {
				return "", false
			}
			targetMentionID := string(mid)
			if action == recordingwire.MentionActionRelay && mid != "" {
				key := mentionRelayedKey(recID, mid)
				s.mu.Lock()
				prevText, hasPrev := s.mentionRelayedText[key]
				if !hasPrev {
					prevText, hasPrev = s.mentionInFlightText[key]
				}
				s.mu.Unlock()
				if hasPrev && normalizeRelayActionText(prevText) != normalizeRelayActionText(payload) {
					// Owner explicitly replied with a relay prefix and a new sentence after an earlier
					// or in-flight relay on this alert: treat it as a fresh relay to the same meeting
					// instead of repeating the already-relayed or in-progress warning.
					targetMentionID = ""
				}
			}
			resp, err := s.HandleMentionCardAction(ctx, recID, targetMentionID, string(action), payload)
			if err != nil {
				return err.Error(), true
			}
			if resp != nil && resp.Toast != nil {
				return resp.Toast.Content, true
			}
			return i18n.T(lang, "botcard-meeting.mention_toast_keep"), true
		}
	}

	// 2. Explicit unambiguous relay command in Feishu DM ("in the meeting say: ...", "answer for me: ...").
	relayText, ok := parseRelayCommand(text)
	if !ok {
		return "", false
	}
	sess, count := s.onlyActiveSession()
	if count > 1 {
		return i18n.T(lang, "botcard-meeting.relay_failed_multiple_meetings"), true
	}
	if sess == nil {
		return i18n.T(lang, "botcard-meeting.relay_failed_no_meeting"), true
	}
	sess.mu.Lock()
	recID := sess.recordingID
	sess.mu.Unlock()

	baseCtx, hasRunCtx := s.relayBaseCtx()
	req := recordingwire.CaptureRelayRequest{
		RecordingID: recordingwire.ID(recID),
		RelayID:     recordingwire.RelayID(fmt.Sprintf("dm-%d", s.clock().UTC().UnixNano())),
		Text:        relayText,
	}
	if hasRunCtx {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			rctx, cancel := context.WithTimeout(baseCtx, relayTotalBudget)
			defer cancel()
			res, found, err := s.RelayMessage(rctx, req)
			var msg string
			switch {
			case err != nil:
				msg = err.Error()
			case !found:
				msg = i18n.T(lang, "botcard-meeting.relay_failed_no_meeting")
			default:
				msg = formatRelayOwnerFeedback(lang, res, relayText)
			}
			client, ownerOpenID, _, ok := sess.toOwner()
			if ok && client != nil && ownerOpenID != "" {
				nctx, ncancel := context.WithTimeout(rctx, cardCallTimeout)
				uuid := "dmres-" + string(req.RelayID)
				if len(uuid) > 50 {
					uuid = uuid[:50]
				}
				_, _, _ = client.SendUser(nctx, ownerOpenID, botcard.TypeText, botcard.TextContent(msg), uuid)
				ncancel()
			}
		}()
		return i18n.T(lang, "botcard-meeting.relay_in_progress"), true
	}

	rctx, cancel := context.WithTimeout(baseCtx, relayTotalBudget)
	defer cancel()
	res, found, err := s.RelayMessage(rctx, req)
	if err != nil {
		return err.Error(), true
	}
	if !found {
		return i18n.T(lang, "botcard-meeting.relay_failed_no_meeting"), true
	}
	return formatRelayOwnerFeedback(lang, res, relayText), true
}

func formatRelayOwnerFeedback(lang i18n.Lang, res recordingwire.CaptureRelayResult, text string) string {
	args := i18n.Args{"text": text}
	switch res.Delivery {
	case recordingwire.RelayDeliverySpoken:
		return i18n.T(lang, "botcard-meeting.relay_done_spoken", args)
	case recordingwire.RelayDeliveryChat:
		switch res.Reason {
		case recordingwire.RelayReasonNoAudioPermission:
			return i18n.T(lang, "botcard-meeting.relay_done_chat_no_audio", args)
		case recordingwire.RelayReasonNoSilenceGap:
			return i18n.T(lang, "botcard-meeting.relay_done_chat_no_gap", args)
		case recordingwire.RelayReasonTooLongForVoice:
			return i18n.T(lang, "botcard-meeting.relay_done_chat_too_long", args)
		default:
			return i18n.T(lang, "botcard-meeting.relay_done_chat_tts", args)
		}
	default:
		switch res.Reason {
		case recordingwire.RelayReasonSessionNotFound:
			return i18n.T(lang, "botcard-meeting.relay_failed_no_meeting")
		case recordingwire.RelayReasonPartialSpeech:
			return i18n.T(lang, "botcard-meeting.relay_failed_partial")
		default:
			return i18n.T(lang, "botcard-meeting.relay_failed_chat")
		}
	}
}

// Unambiguous owner relay command prefixes (ambiguous phrases like "帮我说：" are intentionally excluded, S5).
var relayCommandPrefixes = []string{
	"in the meeting say:", "in the meeting say：", // i18n-ignore: owner relay command triggers
	"say in the meeting:", "say in meeting:",
	"say this for me:", "say this for me：", // i18n-ignore: owner relay command triggers
	"answer for me:", "answer for me：", // i18n-ignore: owner relay command triggers
	"在会里说：", "在会里说:", "会里说：", "会里说:", "会议里说：", "会议里说:", "帮我在会里说：", "帮我在会里说:", // i18n-ignore: owner relay command triggers
	"替我说：", "替我说:", "替我答：", "替我答:", // i18n-ignore: owner relay command triggers
	"会議で言って：", "会議で言って:", "会議で伝えて：", "会議で伝えて:", "代わりに伝えて：", "代わりに伝えて:", // i18n-ignore: owner relay command triggers
}

func parseRelayCommand(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	runes := []rune(trimmed)
	for _, p := range relayCommandPrefixes {
		prunes := []rune(p)
		if len(runes) >= len(prunes) && strings.EqualFold(string(runes[:len(prunes)]), p) {
			body := strings.TrimSpace(string(runes[len(prunes):]))
			if body != "" {
				return body, true
			}
		}
	}
	return "", false
}

// parseMentionDMReply parses replies to a mention alert card: only explicit quick replies or
// unambiguous relay prefixes are handled; free-form text/questions return ok=false so they go to Persona (S4).
func parseMentionDMReply(raw string) (recordingwire.MentionAction, string, bool) {
	trimmed := strings.TrimSpace(raw)
	lower := strings.ToLower(trimmed)
	switch lower {
	case "keep listening", "keep", "继续听", "继续旁听", "このまま聴く": // i18n-ignore: owner DM quick replies
		return recordingwire.MentionActionKeepListening, "", true
	case "i am joining now", "i'm joining now", "i am joining", "i'm joining", "joining now", "joining", "我马上进来", "马上进来", "我进来", "すぐ参加します", "すぐ参加": // i18n-ignore: owner DM quick replies
		return recordingwire.MentionActionJoining, "", true
	}
	if body, ok := parseRelayCommand(trimmed); ok {
		return recordingwire.MentionActionRelay, body, true
	}
	return "", "", false
}

// handleDeferredVoiceAnswer routes an answer that voice suppressed because it arrived too late (>~8 s)
// to the meeting chat, or falls back to sending it only to the owner's Feishu DM when chat is unavailable.
func (sess *session) handleDeferredVoiceAnswer(ctx context.Context, answer string) {
	clean := strings.TrimSpace(answer)
	if clean == "" || sess == nil || sess.svc == nil || sess.svc.host == nil {
		return
	}
	lang := sess.svc.host.UserLang()
	sess.mu.Lock()
	recID := sess.recordingID
	title := sess.topic
	sess.mu.Unlock()
	if title == "" {
		title = i18n.T(lang, "botcard-meeting.default_title")
	}
	uuid := fmt.Sprintf("late-%d", sess.svc.clock().UTC().UnixNano())
	chatMsg := i18n.T(lang, "botcard-meeting.late_answer_chat", i18n.Args{"answer": clean})
	if err := sess.postMeetingChat(ctx, chatMsg, uuid); err == nil {
		sess.svc.logf("meetingbot: late answer posted to meeting chat recording=%s", recID)
		return
	}
	dmMsg := i18n.T(lang, "botcard-meeting.late_answer_owner_dm", i18n.Args{"title": title, "answer": clean})
	client, ownerOpenID, _, ok := sess.toOwner()
	if !ok || client == nil || ownerOpenID == "" {
		return
	}
	baseCtx, _ := sess.svc.relayBaseCtx()
	sendCtx, cancel := context.WithTimeout(baseCtx, cardCallTimeout)
	defer cancel()
	msgID, _, err := client.SendUser(sendCtx, ownerOpenID, botcard.TypeText, botcard.TextContent(dmMsg), uuid)
	if err != nil {
		sess.svc.logf("meetingbot: late answer owner DM failed recording=%s: %s", recID, errCategory(err))
		return
	}
	sess.svc.recordMeetingMessage(sendCtx, msgID, botcard.MeetingMessageKindLateAnswer, recID, "")
	sess.svc.logf("meetingbot: late answer sent to owner DM recording=%s", recID)
}
