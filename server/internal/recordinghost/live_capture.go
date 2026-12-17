package recordinghost

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/recordingwire"
)

const (
	// MaxRelayTextRunes bounds an approved relay utterance's length in runes.
	MaxRelayTextRunes = 500
	// DefaultLiveContextMax is the default number of lines returned by LiveMeetingContext.
	DefaultLiveContextMax = 50
	// MaxLiveContextLimit caps the max query parameter on LiveMeetingContext.
	MaxLiveContextLimit = 200

	maxLiveBufferedLines = 500
)

var (
	// ErrInvalidRelayDelivery is returned when a relay request names an unsupported delivery mode.
	ErrInvalidRelayDelivery = errors.New("relay delivery must be speak or post")
	// ErrEmptyRelayText is returned when a relay request has blank text.
	ErrEmptyRelayText = errors.New("relay text is required")
	// ErrRelayTextTooLong is returned when a relay request exceeds MaxRelayTextRunes.
	ErrRelayTextTooLong = errors.New("relay text is too long")
)

// LiveEventSink receives provider-neutral live meeting events teed from Capture.
type LiveEventSink func(ev recordingwire.MeetingLiveEvent)

// LiveHub holds provider-neutral live meeting state, event sinks, and relay handlers
// for a wrapped Capture port without growing modules/recording.
type LiveHub struct {
	emitMu sync.Mutex
	mu     sync.Mutex

	nextSink      uint64
	sinks         map[uint64]LiveEventSink
	sessions      map[string]*liveSession
	relayHandlers map[recordingwire.CaptureKind]recordingwire.CaptureRelayHandler
}

type liveSession struct {
	provider       string
	title          string
	startedAt      time.Time
	attendance     string
	canSpeak       bool
	started        bool
	ended          bool
	botNames       []string
	seq            int64
	lastAppendNext int
	lines          []recordingwire.MeetingLiveEvent
}

// NewLiveHub constructs an empty provider-neutral live meeting hub.
func NewLiveHub() *LiveHub {
	return &LiveHub{
		sinks:         map[uint64]LiveEventSink{},
		sessions:      map[string]*liveSession{},
		relayHandlers: map[recordingwire.CaptureKind]recordingwire.CaptureRelayHandler{},
	}
}

var layerHubs sync.Map // comparable Layer → *LiveHub

func hubForLayer(l Layer) *LiveHub {
	if l != nil {
		if t := reflect.TypeOf(l); t != nil && t.Comparable() {
			if existing, ok := layerHubs.Load(l); ok {
				return existing.(*LiveHub)
			}
			h := NewLiveHub()
			actual, _ := layerHubs.LoadOrStore(l, h)
			return actual.(*LiveHub)
		}
	}
	return NewLiveHub()
}

type liveHubProvider interface {
	liveHub() *LiveHub
}

// LiveHubOf returns the LiveHub attached to a wrapped Capture, or nil if c is not wrapped.
func LiveHubOf(c Capture) *LiveHub {
	if p, ok := c.(liveHubProvider); ok {
		return p.liveHub()
	}
	return nil
}

// AddEventSink registers fn to receive teed meeting.live events and returns an unregister function.
func (h *LiveHub) AddEventSink(fn LiveEventSink) func() {
	if h == nil || fn == nil {
		return func() {}
	}
	h.mu.Lock()
	h.nextSink++
	id := h.nextSink
	if h.sinks == nil {
		h.sinks = map[uint64]LiveEventSink{}
	}
	h.sinks[id] = fn
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		delete(h.sinks, id)
		h.mu.Unlock()
	}
}

// RegisterRelayHandler registers or removes a provider-neutral relay handler for capture kind.
func (h *LiveHub) RegisterRelayHandler(kind recordingwire.CaptureKind, fn recordingwire.CaptureRelayHandler) {
	if h == nil || kind == "" {
		return
	}
	h.mu.Lock()
	if h.relayHandlers == nil {
		h.relayHandlers = map[recordingwire.CaptureKind]recordingwire.CaptureRelayHandler{}
	}
	if fn == nil {
		delete(h.relayHandlers, kind)
	} else {
		h.relayHandlers[kind] = fn
	}
	h.mu.Unlock()
}

// SetBotDisplayNames records the meeting bot's display names for recID so consumers can distinguish
// references to the bot from references to the owner.
func (h *LiveHub) SetBotDisplayNames(recID string, names []string) {
	recID = strings.TrimSpace(recID)
	if h == nil || recID == "" {
		return
	}
	clean := recordingwire.NormalizeBotNames(names)
	h.mu.Lock()
	s := h.sessionLocked(recID)
	s.botNames = clean
	h.mu.Unlock()
}

// BotDisplayNames returns a defensive copy of the bot display names recorded for recID.
func (h *LiveHub) BotDisplayNames(recID string) []string {
	recID = strings.TrimSpace(recID)
	if h == nil || recID == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.sessions[recID]; s != nil && len(s.botNames) > 0 {
		return slices.Clone(s.botNames)
	}
	return nil
}

// Relay dispatches an approved relay request to the active capture provider holding recID.
func (h *LiveHub) Relay(ctx context.Context, cap Capture, recID string, delivery recordingwire.RelayMode, rawText, requestID string) (recordingwire.CaptureRelayResult, error) {
	if !delivery.Valid() {
		return recordingwire.CaptureRelayResult{}, ErrInvalidRelayDelivery
	}
	text := strings.TrimSpace(rawText)
	if text == "" {
		return recordingwire.CaptureRelayResult{}, ErrEmptyRelayText
	}
	if utf8.RuneCountInString(text) > MaxRelayTextRunes {
		return recordingwire.CaptureRelayResult{}, ErrRelayTextTooLong
	}

	preferred := h.preferredKind(ctx, cap, recID)
	req := recordingwire.CaptureRelayRequest{
		RecordingID: recordingwire.ID(recID),
		RelayID:     newRelayID(),
		RequestID:   recordingwire.RelayRequestID(strings.TrimSpace(requestID)),
		Delivery:    delivery,
		Text:        text,
	}

	handlers := h.orderedRelayHandlers(preferred)
	for _, fn := range handlers {
		res, ok, err := fn(ctx, req)
		if !ok {
			continue
		}
		if err != nil {
			return recordingwire.CaptureRelayResult{
				RelayID:  req.RelayID,
				Delivery: recordingwire.RelayDeliveryFailed,
				Reason:   res.Reason,
			}, err
		}
		if res.RelayID == "" {
			res.RelayID = req.RelayID
		}
		return res, nil
	}
	return recordingwire.CaptureRelayResult{
		RelayID:  req.RelayID,
		Delivery: recordingwire.RelayDeliveryFailed,
		Reason:   recordingwire.RelayReasonSessionNotFound,
	}, nil
}

func (h *LiveHub) preferredKind(ctx context.Context, cap Capture, recID string) recordingwire.CaptureKind {
	if h != nil {
		h.mu.Lock()
		if s := h.sessions[recID]; s != nil && s.provider != "" {
			p := recordingwire.CaptureKind(s.provider)
			h.mu.Unlock()
			return p
		}
		h.mu.Unlock()
	}
	if cap != nil {
		if actives, err := cap.ActiveCaptures(ctx, ""); err == nil {
			for _, ac := range actives {
				if string(ac.ID) == recID {
					return providerKindOf(ac)
				}
			}
		}
	}
	return ""
}

func (h *LiveHub) orderedRelayHandlers(preferred recordingwire.CaptureKind) []recordingwire.CaptureRelayHandler {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []recordingwire.CaptureRelayHandler
	if preferred != "" {
		if fn := h.relayHandlers[preferred]; fn != nil {
			out = append(out, fn)
		}
	}
	keys := make([]recordingwire.CaptureKind, 0, len(h.relayHandlers))
	for k := range h.relayHandlers {
		if k != preferred {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if fn := h.relayHandlers[k]; fn != nil {
			out = append(out, fn)
		}
	}
	return out
}

// LiveMeetings lists active server-captured meetings from Capture.ActiveCaptures, LiveSnapshot,
// and in-memory live state. Core never includes owner display names or aliases.
func (h *LiveHub) LiveMeetings(ctx context.Context, cap Capture) (recordingwire.LiveMeetingsResponse, error) {
	out := recordingwire.LiveMeetingsResponse{Meetings: []recordingwire.LiveMeetingSummary{}}
	if cap == nil {
		return out, nil
	}
	actives, err := cap.ActiveCaptures(ctx, "")
	if err != nil {
		return out, err
	}
	for _, ac := range actives {
		id := string(ac.ID)
		var snap recordingwire.CaptureLiveSnapshot
		if s, serr := cap.LiveSnapshot(ctx, id); serr == nil {
			snap = s
		}
		out.Meetings = append(out.Meetings, h.buildSummary(ac, snap))
	}
	return out, nil
}

// LiveMeetingContext returns metadata and recent transcript lines (in S1 MeetingLiveEvent shape)
// for an active meeting id, reading from live state or falling back to persisted ActiveCaptures and
// LiveSnapshot after restart.
func (h *LiveHub) LiveMeetingContext(ctx context.Context, cap Capture, id string, since int64, max int) (recordingwire.LiveMeetingContext, bool, error) {
	id = strings.TrimSpace(id)
	if cap == nil || id == "" {
		return recordingwire.LiveMeetingContext{}, false, nil
	}
	if max <= 0 {
		max = DefaultLiveContextMax
	}
	if max > MaxLiveContextLimit {
		max = MaxLiveContextLimit
	}
	if since < 0 {
		since = 0
	}

	actives, err := cap.ActiveCaptures(ctx, "")
	if err != nil {
		return recordingwire.LiveMeetingContext{}, false, err
	}
	var match *recordingwire.ActiveCapture
	for i := range actives {
		if string(actives[i].ID) == id {
			match = &actives[i]
			break
		}
	}
	if match == nil {
		return recordingwire.LiveMeetingContext{}, false, nil
	}

	var snap recordingwire.CaptureLiveSnapshot
	if s, serr := cap.LiveSnapshot(ctx, id); serr == nil {
		snap = s
	}
	summary := h.buildSummary(*match, snap)

	lines, latestSeq := h.contextLines(id, summary.Provider, *match, snap)
	selected := filterContextLines(lines, since, max)
	return recordingwire.LiveMeetingContext{
		ID:         summary.ID,
		Provider:   summary.Provider,
		Title:      summary.Title,
		StartedAt:  summary.StartedAt,
		Attendance: summary.Attendance,
		CanSpeak:   summary.CanSpeak,
		BotNames:   summary.BotNames,
		LatestSeq:  latestSeq,
		Lines:      selected,
	}, true, nil
}

func (h *LiveHub) buildSummary(ac recordingwire.ActiveCapture, snap recordingwire.CaptureLiveSnapshot) recordingwire.LiveMeetingSummary {
	id := string(ac.ID)
	provider := string(providerKindOf(ac))
	var calTitle string
	if ac.Calendar != nil {
		calTitle = strings.TrimSpace(ac.Calendar.Title)
	}
	title := cmp.Or(strings.TrimSpace(snap.Title), strings.TrimSpace(ac.Title), calTitle)
	startedAt := ac.StartedAt
	if startedAt.IsZero() {
		startedAt = snap.StartedAt
	}
	attendance := strings.TrimSpace(ac.Attendance)
	var canSpeak bool
	var botNames []string
	if h != nil {
		h.mu.Lock()
		if s := h.sessions[id]; s != nil {
			if provider == "" {
				provider = s.provider
			}
			if title == "" {
				title = s.title
			}
			if startedAt.IsZero() {
				startedAt = s.startedAt
			}
			if s.attendance != "" {
				attendance = s.attendance
			}
			canSpeak = s.canSpeak
			if len(s.botNames) > 0 {
				botNames = slices.Clone(s.botNames)
			}
		}
		h.mu.Unlock()
	}
	return recordingwire.LiveMeetingSummary{
		ID:         recordingwire.ID(id),
		Provider:   provider,
		Title:      title,
		StartedAt:  startedAt,
		Attendance: attendance,
		CanSpeak:   canSpeak,
		BotNames:   botNames,
	}
}

func (h *LiveHub) contextLines(id, provider string, ac recordingwire.ActiveCapture, snap recordingwire.CaptureLiveSnapshot) ([]recordingwire.MeetingLiveEvent, int64) {
	if h != nil {
		h.mu.Lock()
		if s := h.sessions[id]; s != nil && len(s.lines) > 0 {
			cp := make([]recordingwire.MeetingLiveEvent, len(s.lines))
			for i, ev := range s.lines {
				ev.Speaker = ev.Speaker.Clone()
				if ev.Provider == "" {
					ev.Provider = provider
				}
				cp[i] = ev
			}
			latest := s.seq
			h.mu.Unlock()
			return cp, latest
		}
		h.mu.Unlock()
	}

	// Restart recovery path: rebuild S1-shaped lines from persisted live.json (LiveSnapshot.LiveSegments)
	// or fall back to persisted segments.json (ActiveCapture.Segments).
	if len(snap.LiveSegments) > 0 {
		out := make([]recordingwire.MeetingLiveEvent, 0, len(snap.LiveSegments))
		var latest int64
		for i, seg := range snap.LiveSegments {
			seq := int64(i + 1)
			latest = seq
			if strings.TrimSpace(seg.Text) == "" {
				continue
			}
			start, end := seg.Start, seg.End
			out = append(out, recordingwire.MeetingLiveEvent{
				RecordingID: recordingwire.ID(id),
				Provider:    provider,
				Kind:        recordingwire.MeetingLiveLine,
				Seq:         seq,
				Start:       &start,
				End:         &end,
				Text:        seg.Text,
				Speaker:     seg.Speaker.Clone(),
			})
		}
		return out, latest
	}

	if len(ac.Segments) > 0 {
		out := make([]recordingwire.MeetingLiveEvent, 0, len(ac.Segments))
		var latest int64
		for i, seg := range ac.Segments {
			seq := int64(i + 1)
			latest = seq
			if strings.TrimSpace(seg.Text) == "" {
				continue
			}
			start, end := seg.Start, seg.End
			var sp *recordingwire.Speaker
			if label := strings.TrimSpace(string(seg.Speaker)); label != "" {
				// Persisted RecordingSegment has no verified provider owner flag; never infer Owner from a label.
				sp = &recordingwire.Speaker{Label: label, Owner: false}
			}
			out = append(out, recordingwire.MeetingLiveEvent{
				RecordingID: recordingwire.ID(id),
				Provider:    provider,
				Kind:        recordingwire.MeetingLiveLine,
				Seq:         seq,
				Start:       &start,
				End:         &end,
				Text:        seg.Text,
				Speaker:     sp,
			})
		}
		return out, latest
	}
	return []recordingwire.MeetingLiveEvent{}, 0
}

func filterContextLines(all []recordingwire.MeetingLiveEvent, since int64, max int) []recordingwire.MeetingLiveEvent {
	if len(all) == 0 {
		return []recordingwire.MeetingLiveEvent{}
	}
	if since <= 0 {
		if len(all) > max {
			all = all[len(all)-max:]
		}
		return slices.Clone(all)
	}
	out := make([]recordingwire.MeetingLiveEvent, 0, min(len(all), max))
	for _, ev := range all {
		if ev.Seq > since {
			out = append(out, ev)
			if len(out) >= max {
				break
			}
		}
	}
	return out
}

func (h *LiveHub) sessionLocked(id string) *liveSession {
	if h.sessions == nil {
		h.sessions = map[string]*liveSession{}
	}
	s := h.sessions[id]
	if s == nil {
		s = &liveSession{}
		h.sessions[id] = s
	}
	return s
}

func (h *LiveHub) emit(id string, build func(s *liveSession) (recordingwire.MeetingLiveEvent, bool)) {
	if h == nil || strings.TrimSpace(id) == "" {
		return
	}
	h.emitMu.Lock()
	defer h.emitMu.Unlock()

	h.mu.Lock()
	s := h.sessionLocked(id)
	ev, ok := build(s)
	if !ok {
		h.mu.Unlock()
		return
	}
	s.seq++
	ev.RecordingID = recordingwire.ID(id)
	ev.Provider = s.provider
	ev.Seq = s.seq
	if ev.Kind == recordingwire.MeetingLiveLine {
		stored := ev
		stored.Speaker = ev.Speaker.Clone()
		s.lines = append(s.lines, stored)
		if len(s.lines) > maxLiveBufferedLines {
			s.lines = s.lines[len(s.lines)-maxLiveBufferedLines:]
		}
	}
	sinks := make([]LiveEventSink, 0, len(h.sinks))
	for _, fn := range h.sinks {
		if fn != nil {
			sinks = append(sinks, fn)
		}
	}
	h.mu.Unlock()

	for _, fn := range sinks {
		delivered := ev
		delivered.Speaker = ev.Speaker.Clone()
		if ev.State != nil {
			cp := *ev.State
			delivered.State = &cp
		}
		fn(delivered)
	}
}

func (h *LiveHub) onPut(id string, u recordingwire.RecordingUpload) {
	if h == nil {
		return
	}
	provider := ""
	if u.Capture != nil && u.Capture.Kind != "" {
		provider = string(u.Capture.Kind)
	} else if u.Device != "" {
		provider = strings.TrimSpace(u.Device)
	}
	ended := u.Complete || u.EndedAt != nil
	h.emit(id, func(s *liveSession) (recordingwire.MeetingLiveEvent, bool) {
		if provider != "" {
			s.provider = provider
		}
		if t := strings.TrimSpace(u.Title); t != "" {
			s.title = t
		}
		if !u.StartedAt.IsZero() {
			s.startedAt = u.StartedAt
		}
		if att := strings.TrimSpace(u.Attendance); att != "" {
			s.attendance = att
		}
		if ended {
			if s.ended {
				return recordingwire.MeetingLiveEvent{}, false
			}
			s.ended = true
			s.canSpeak = false
			return recordingwire.MeetingLiveEvent{
				Kind: recordingwire.MeetingLiveState,
				State: &recordingwire.MeetingLiveStatePayload{
					Phase:      recordingwire.MeetingLivePhaseEnded,
					Attendance: s.attendance,
					CanSpeak:   false,
				},
			}, true
		}
		if u.Capture != nil && !s.started {
			s.started = true
			return recordingwire.MeetingLiveEvent{
				Kind: recordingwire.MeetingLiveState,
				State: &recordingwire.MeetingLiveStatePayload{
					Phase:      recordingwire.MeetingLivePhaseStarted,
					Attendance: s.attendance,
					CanSpeak:   s.canSpeak,
				},
			}, true
		}
		return recordingwire.MeetingLiveEvent{}, false
	})
}

func (h *LiveHub) onLine(id string, line recordingwire.CaptureLine) {
	if h == nil || strings.TrimSpace(line.Text) == "" {
		return
	}
	start, end := line.Start, line.End
	speaker := line.Speaker.Clone()
	h.emit(id, func(s *liveSession) (recordingwire.MeetingLiveEvent, bool) {
		if int64(line.N) > s.seq {
			s.seq = int64(line.N)
		}
		return recordingwire.MeetingLiveEvent{
			Kind:    recordingwire.MeetingLiveLine,
			Start:   &start,
			End:     &end,
			Text:    line.Text,
			Speaker: speaker,
		}, true
	})
}

func (h *LiveHub) onInterim(id string, start float64, text string) {
	if h == nil || strings.TrimSpace(text) == "" {
		return
	}
	at := start
	h.emit(id, func(_ *liveSession) (recordingwire.MeetingLiveEvent, bool) {
		return recordingwire.MeetingLiveEvent{
			Kind:  recordingwire.MeetingLiveInterim,
			Start: &at,
			Text:  text,
		}, true
	})
}

func (h *LiveHub) onAppendLive(id string, from int, segs []recordingwire.LiveSegment, next int) {
	if h == nil || len(segs) == 0 {
		return
	}
	h.mu.Lock()
	s := h.sessionLocked(id)
	prevNext := s.lastAppendNext
	if from > prevNext {
		// Seed sequence after a restart so newly appended lines continue strictly past persisted lines.
		prevNext = from
		if int64(from) > s.seq {
			s.seq = int64(from)
		}
	}
	startIdx := 0
	if prevNext > from {
		startIdx = prevNext - from
	}
	if next > s.lastAppendNext {
		s.lastAppendNext = next
	}
	h.mu.Unlock()

	if startIdx >= len(segs) {
		return
	}
	for _, raw := range segs[startIdx:] {
		clean := recordingwire.CleanLive(raw)
		if strings.TrimSpace(clean.Text) == "" {
			continue
		}
		start, end := clean.Start, clean.End
		speaker := clean.Speaker.Clone()
		h.emit(id, func(_ *liveSession) (recordingwire.MeetingLiveEvent, bool) {
			return recordingwire.MeetingLiveEvent{
				Kind:    recordingwire.MeetingLiveLine,
				Start:   &start,
				End:     &end,
				Text:    clean.Text,
				Speaker: speaker,
			}, true
		})
	}
}

func (h *LiveHub) onState(id string, phase recordingwire.MeetingLivePhase, attendance *string, canSpeak *bool) {
	if h == nil {
		return
	}
	h.emit(id, func(s *liveSession) (recordingwire.MeetingLiveEvent, bool) {
		changed := false
		if attendance != nil && *attendance != s.attendance {
			s.attendance = *attendance
			changed = true
		}
		if canSpeak != nil && *canSpeak != s.canSpeak {
			s.canSpeak = *canSpeak
			changed = true
		}
		switch phase {
		case recordingwire.MeetingLivePhaseStarted:
			if !s.started {
				s.started = true
				s.ended = false
				changed = true
			}
		case recordingwire.MeetingLivePhaseEnded:
			if !s.ended {
				s.ended = true
				s.canSpeak = false
				changed = true
			}
		}
		if !changed {
			return recordingwire.MeetingLiveEvent{}, false
		}
		return recordingwire.MeetingLiveEvent{
			Kind: recordingwire.MeetingLiveState,
			State: &recordingwire.MeetingLiveStatePayload{
				Phase:      phase,
				Attendance: s.attendance,
				CanSpeak:   s.canSpeak,
			},
		}, true
	})
}

func providerKindOf(ac recordingwire.ActiveCapture) recordingwire.CaptureKind {
	if ac.Capture.Kind != "" {
		return ac.Capture.Kind
	}
	if ac.Device != "" {
		return recordingwire.CaptureKind(strings.TrimSpace(ac.Device))
	}
	return ""
}

func newRelayID() recordingwire.RelayID {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return recordingwire.RelayID("rly-" + hex.EncodeToString(b[:]))
}

// ---- Capture & CaptureFeed wrappers ----

type captureOwnerMarker interface {
	MarkCaptureOwnerAsked(ctx context.Context, id string, at time.Time) error
}

type captureCaptionAsker interface {
	AskFromCaptions(ctx context.Context, id, askID string, at float64) (recordingwire.LiveAsk, error)
}

type liveCapture struct {
	Capture
	hub *LiveHub
}

var (
	_ Capture                             = (*liveCapture)(nil)
	_ recordingwire.CaptureRelayRegistrar = (*liveCapture)(nil)
	_ liveHubProvider                     = (*liveCapture)(nil)
)

// WrapCapture wraps raw with hub so Capture callbacks, AppendLive, state transitions, and the
// provider-neutral relay registrar all flow through hub while preserving optional Capture interfaces.
func WrapCapture(raw Capture, hub *LiveHub) Capture {
	if raw == nil {
		return nil
	}
	if existing := LiveHubOf(raw); existing != nil && (hub == nil || existing == hub) {
		return raw
	}
	if hub == nil {
		hub = NewLiveHub()
	}
	lc := &liveCapture{Capture: raw, hub: hub}
	marker, hasMarker := raw.(captureOwnerMarker)
	asker, hasAsker := raw.(captureCaptionAsker)
	switch {
	case hasMarker && hasAsker:
		return struct {
			*liveCapture
			captureOwnerMarker
			captureCaptionAsker
		}{lc, marker, asker}
	case hasMarker:
		return struct {
			*liveCapture
			captureOwnerMarker
		}{lc, marker}
	case hasAsker:
		return struct {
			*liveCapture
			captureCaptionAsker
		}{lc, asker}
	default:
		return lc
	}
}

func (c *liveCapture) liveHub() *LiveHub { return c.hub }

func (c *liveCapture) RegisterRelayHandler(kind recordingwire.CaptureKind, fn recordingwire.CaptureRelayHandler) {
	c.hub.RegisterRelayHandler(kind, fn)
}

func (c *liveCapture) SetBotDisplayNames(recID string, names []string) {
	c.hub.SetBotDisplayNames(recID, names)
}

func (c *liveCapture) Put(ctx context.Context, id string, u recordingwire.RecordingUpload) (recordingwire.RecordingPut, error) {
	put, err := c.Capture.Put(ctx, id, u)
	if err == nil {
		c.hub.onPut(id, u)
	}
	return put, err
}

func (c *liveCapture) OpenFeed(ctx context.Context, id string, cb CaptureCallbacks) (CaptureFeed, error) {
	wrappedCB := cb
	wrappedCB.OnLine = func(line CaptureLine) {
		c.hub.onLine(id, line)
		if cb.OnLine != nil {
			cb.OnLine(line)
		}
	}
	wrappedCB.OnInterim = func(start float64, text string) {
		c.hub.onInterim(id, start, text)
		if cb.OnInterim != nil {
			cb.OnInterim(start, text)
		}
	}
	wrappedCB.OnAttendance = func(attendance string) {
		att := strings.TrimSpace(attendance)
		c.hub.onState(id, "", &att, nil)
		if cb.OnAttendance != nil {
			cb.OnAttendance(attendance)
		}
	}
	wrappedCB.OnStop = func() {
		canSpeak := false
		c.hub.onState(id, recordingwire.MeetingLivePhaseEnded, nil, &canSpeak)
		if cb.OnStop != nil {
			cb.OnStop()
		}
	}
	feed, err := c.Capture.OpenFeed(ctx, id, wrappedCB)
	if err != nil {
		return nil, err
	}
	return &liveCaptureFeed{CaptureFeed: feed, hub: c.hub, id: id}, nil
}

func (c *liveCapture) Stop(ctx context.Context, id string) (CaptureStopState, error) {
	st, err := c.Capture.Stop(ctx, id)
	if err == nil {
		canSpeak := false
		c.hub.onState(id, recordingwire.MeetingLivePhaseEnded, nil, &canSpeak)
	}
	return st, err
}

func (c *liveCapture) SetAttendance(ctx context.Context, id, attendance string) error {
	err := c.Capture.SetAttendance(ctx, id, attendance)
	if err == nil {
		att := strings.TrimSpace(attendance)
		c.hub.onState(id, "", &att, nil)
	}
	return err
}

func (c *liveCapture) AppendLive(ctx context.Context, id string, from int, segs []recordingwire.LiveSegment) (int, error) {
	next, err := c.Capture.AppendLive(ctx, id, from, segs)
	if err == nil {
		c.hub.onAppendLive(id, from, segs, next)
	}
	return next, err
}

type liveCaptureFeed struct {
	CaptureFeed
	hub *LiveHub
	id  string
}

func (f *liveCaptureFeed) Start(timeline *recordingwire.Timeline) error {
	err := f.CaptureFeed.Start(timeline)
	if err == nil {
		f.hub.onState(f.id, recordingwire.MeetingLivePhaseStarted, nil, nil)
	}
	return err
}

func (f *liveCaptureFeed) Role(at float64, attendance string) error {
	err := f.CaptureFeed.Role(at, attendance)
	if err == nil {
		att := strings.TrimSpace(attendance)
		f.hub.onState(f.id, "", &att, nil)
	}
	return err
}

func (f *liveCaptureFeed) SetCanSpeak(canSpeak bool) {
	f.CaptureFeed.SetCanSpeak(canSpeak)
	v := canSpeak
	f.hub.onState(f.id, "", nil, &v)
}

func (f *liveCaptureFeed) End(at float64) error {
	err := f.CaptureFeed.End(at)
	if err == nil {
		canSpeak := false
		f.hub.onState(f.id, recordingwire.MeetingLivePhaseEnded, nil, &canSpeak)
	}
	return err
}

func (f *liveCaptureFeed) Close() error {
	err := f.CaptureFeed.Close()
	canSpeak := false
	f.hub.onState(f.id, "", nil, &canSpeak)
	return err
}
