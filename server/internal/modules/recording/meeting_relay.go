package recording

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/recordingwire"
)

const maxRelayTextRunes = 500

var (
	errBadMentionAction = errors.New("mention action must be keep_listening, relay, or joining")
	errMentionNotFound  = errors.New("mention not found")
	errEmptyRelayText   = errors.New("relay text is required")
	errRelayTextTooLong = errors.New("relay text is too long")
)

var _ recordingwire.CaptureProxyRegistrar = capturePort{}

func (c capturePort) RegisterRelayHandler(kind recordingwire.CaptureKind, fn recordingwire.CaptureRelayHandler) {
	if c.s == nil || kind == "" {
		return
	}
	c.s.relayHandlersMu.Lock()
	if c.s.relayHandlers == nil {
		c.s.relayHandlers = map[recordingwire.CaptureKind]recordingwire.CaptureRelayHandler{}
	}
	if fn == nil {
		delete(c.s.relayHandlers, kind)
	} else {
		c.s.relayHandlers[kind] = fn
	}
	c.s.relayHandlersMu.Unlock()
}

func (c capturePort) RegisterMentionHandler(kind recordingwire.CaptureKind, fn recordingwire.CaptureMentionHandler) {
	if c.s == nil || kind == "" {
		return
	}
	c.s.mentionHandlersMu.Lock()
	if c.s.mentionHandlers == nil {
		c.s.mentionHandlers = map[recordingwire.CaptureKind]recordingwire.CaptureMentionHandler{}
	}
	if fn == nil {
		delete(c.s.mentionHandlers, kind)
	} else {
		c.s.mentionHandlers[kind] = fn
	}
	c.s.mentionHandlersMu.Unlock()
}

func (s *Recordings) dispatchMentionHandlers(ctx context.Context, rec recordingwire.Recording, mention recordingwire.LiveMention) {
	preferred := captureKindForRecording(rec)
	s.mentionHandlersMu.RLock()
	var handlers []recordingwire.CaptureMentionHandler
	if preferred != "" {
		if fn := s.mentionHandlers[preferred]; fn != nil {
			handlers = append(handlers, fn)
		}
	}
	for k, fn := range s.mentionHandlers {
		if k != preferred && fn != nil {
			handlers = append(handlers, fn)
		}
	}
	s.mentionHandlersMu.RUnlock()
	for _, fn := range handlers {
		fn(ctx, mention)
	}
}

// RelayToMeeting asks the active capture provider holding recID to speak or post text on the owner's behalf.
func (s *Recordings) RelayToMeeting(ctx context.Context, recID string, mentionID recordingwire.MentionID, rawText string) (recordingwire.CaptureRelayResult, error) {
	text := strings.TrimSpace(rawText)
	if text == "" {
		return recordingwire.CaptureRelayResult{}, errEmptyRelayText
	}
	if utf8.RuneCountInString(text) > maxRelayTextRunes {
		return recordingwire.CaptureRelayResult{}, errRelayTextTooLong
	}

	var preferred recordingwire.CaptureKind
	if e, err := s.kbGet(ctx); err == nil {
		if _, rec, rerr := writersOf(e).LiveRead(recID); rerr == nil {
			preferred = captureKindForRecording(rec)
		}
	}

	var ownerName string
	if s.h != nil {
		ownerName = strings.TrimSpace(s.h.Owner(ctx))
	}
	req := recordingwire.CaptureRelayRequest{
		RecordingID: recordingwire.ID(recID),
		RelayID:     newRelayID(),
		MentionID:   mentionID,
		OwnerName:   ownerName,
		Text:        text,
	}

	s.relayHandlersMu.RLock()
	var handlers []recordingwire.CaptureRelayHandler
	if preferred != "" {
		if fn := s.relayHandlers[preferred]; fn != nil {
			handlers = append(handlers, fn)
		}
	}
	for k, fn := range s.relayHandlers {
		if k != preferred && fn != nil {
			handlers = append(handlers, fn)
		}
	}
	s.relayHandlersMu.RUnlock()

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

// SetBotDisplayNames records the meeting bot's display names for recID so its own relayed speech is
// never re-detected as a mention of the owner (nit 13).
func (c capturePort) SetBotDisplayNames(recID string, names []string) {
	if c.s == nil || strings.TrimSpace(recID) == "" {
		return
	}
	clean := recordingwire.NormalizeWatchTerms(names)
	c.s.mentions.mu.Lock()
	rm := c.s.recordingMentionsLocked(recID)
	rm.botNames = clean
	c.s.mentions.mu.Unlock()
}

func (c capturePort) SyncMentionStatus(recID string, mentionID recordingwire.MentionID, action recordingwire.MentionAction, text string, delivery recordingwire.RelayDelivery) {
	if c.s == nil {
		return
	}
	now := c.s.hostNow()
	c.s.mentions.mu.Lock()
	rm := c.s.recordingMentionsLocked(recID)
	if idx, ok := rm.idxByID[mentionID]; ok && idx < len(rm.items) {
		switch action {
		case recordingwire.MentionActionKeepListening:
			rm.items[idx].Status = recordingwire.MentionStatusKeepListening
		case recordingwire.MentionActionJoining:
			rm.items[idx].Status = recordingwire.MentionStatusJoining
			rm.muted = true
		case recordingwire.MentionActionRelay:
			if delivery != recordingwire.RelayDeliveryFailed {
				rm.items[idx].Status = recordingwire.MentionStatusRelayed
				rm.items[idx].RelayedText = text
				rm.items[idx].RelayDelivery = delivery
			}
		}
		rm.items[idx].UpdatedAt = now
		rm.rev++
	} else if action == recordingwire.MentionActionJoining {
		rm.muted = true
		rm.rev++
	}
	c.s.mentions.mu.Unlock()
	c.s.meetingLiveChanged(recID, []string{recordingwire.PartMentions})
}

func newRelayID() recordingwire.RelayID {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return recordingwire.RelayID("rly-" + hex.EncodeToString(b[:]))
}
