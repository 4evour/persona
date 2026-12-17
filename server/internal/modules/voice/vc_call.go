package voice

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"
)

// Call-side voice conversion (#34065, docs/assistant/voice.md "Voice conversion").
//
// With voice_output convert every speaking call (not dictation, not POST /speak) keeps the upstream's audio output
// (never text-only; in vc_source_voice, else its default voice), hands that audio and the replies' boundaries to a per-call vcBridge
// (evAudio, evReply, evTurnEnd), and takes back 20 ms frames of converted audio into the path the upstream's audio
// takes (upAudioOutLocked): the app's playback, the avatar's PCM, the pacing the insertion gate, echo tail and barge-in
// go by. The captions stay the upstream's transcript. Every cut that clears the app (clearApp) or pauses the call
// clears the bridge, so nothing of a cut reply plays after it.

// callVoiceOutput is how this call's voice is made: the config's choice, but nothing of either for dictation, and for a
// pipeline upstream (it has no voice of its own) TTS when tts_url is set and never conversion.
func (c *conversation) callVoiceOutput(p *Provider) string {
	if c.dictation {
		return VoiceOutputOriginal
	}
	if p != nil && p.Dialect == DialectPipeline {
		if c.pl.cfg.HasTTS() {
			return VoiceOutputTTS
		}
		return VoiceOutputOriginal
	}
	return c.pl.cfg.CallVoiceOutput()
}

// resolveVCVoice picks the converter's voice for this call: the app's when the converter lists it (or lists nothing
// that can be read), else the list's default, else its first, else the app's.
func (c *conversation) resolveVCVoice(ctx context.Context, requested string, ep VCEndpoint) string {
	if !voicePattern.MatchString(requested) {
		requested = ""
	}
	list := c.pl.cat.vcVoices(ctx, ep)
	switch {
	case requested != "" && (len(list.Voices) == 0 || slices.ContainsFunc(list.Voices, func(v VoiceChoice) bool { return v.ID == requested })):
		return requested
	case list.Default != "":
		return list.Default
	case len(list.Voices) > 0:
		return list.Voices[0].ID
	}
	return requested
}

// newCallVCBridge makes the call's bridge once its first session says the rate it speaks at (connect, mu held), and
// has it dial the converter ahead of the first reply.
func (c *conversation) newCallVCBridge(rate int) *vcBridge {
	pl := c.pl
	clock := pl.vcClock
	if clock == nil {
		clock = vcWallClock{}
	}
	b := newVCBridge(vcBridgeConfig{ep: pl.cfg.VC(), voice: c.voice, rate: rate, clock: clock, timings: pl.vcTimings,
		breaker: &pl.vcBreak, onFrame: c.onVCFrame, onReply: c.onVCReply, logf: c.logf})
	b.Warm()
	return b
}

// onVCFrame takes one 20 ms frame from the bridge (its goroutine, mu not held) into the upstream audio's path, unless
// its generation was cleared. It waits for room in the app's queue without mu, and sends only under mu after the
// generation check, so a frame never follows the clear of its reply.
func (c *conversation) onVCFrame(gen uint64, pcm []byte, cut <-chan struct{}) {
	reserve := 0
	if cap(c.out) > 64 {
		reserve = 32
	}
	for {
		c.mu.Lock()
		if c.closed || c.vc == nil || c.vc.Gen() != gen {
			c.mu.Unlock()
			return
		}
		closedCh := c.closedSignalLocked()
		if outSpace := c.outSpace; outSpace != nil {
			select { // a stale signal, before len(c.out) is read
			case <-outSpace:
			default:
			}
			if cap(c.out)-len(c.out) <= reserve {
				c.mu.Unlock()
				select {
				case <-outSpace:
					continue
				case <-cut:
				case <-closedCh:
				case <-c.ctx.Done():
				}
				return
			}
		}
		if out := c.upAudioOutLocked(time.Now(), pcm); out != nil {
			select {
			case c.out <- outFrame{audio: out}:
			case <-c.ctx.Done():
			}
		}
		c.mu.Unlock()
		return
	}
}

// onVCReply takes a reply boundary back from the bridge as the converted audio before it is out: the reply frame
// and the avatar's route open with its audio and close after it, as they do with the upstream's audio at evReply and
// evTurnEnd.
func (c *conversation) onVCReply(gen uint64, start bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.vc == nil || c.vc.Gen() != gen {
		return
	}
	now := time.Now()
	if start {
		if c.av != nil {
			c.avatarUpConverted(now)
		} else {
			c.openReply(now)
		}
		return
	}
	c.upReplyEndLocked(now)
}

// upReplyEndLocked closes the upstream's reply as its audio is out (mu held): at evTurnEnd, or with conversion as the
// bridge has sent its last frame.
func (c *conversation) upReplyEndLocked(now time.Time) {
	if c.av != nil && c.av.upRoute == avatarRouteAvatar {
		c.avatarEnd(0) // its end follows the avatar's playback
	} else {
		c.closeReply(false)
	}
	if c.av != nil {
		c.av.upRoute = "" // the next reply decides again
	}
	c.noteReadbackReplyEndLocked(now)
}

// vcCutLocked drops what the bridge has of the call's speech (mu held): the app drops what it has not played, and the
// avatar the openings kept for replies that will not play now.
func (c *conversation) vcCutLocked() {
	if c.vc != nil {
		c.vc.Clear()
		if c.av != nil {
			c.av.upNext = nil
		}
	}
}

const vcVoicesCacheKey = "voices:vc"

// vcVoices reads the converter's GET …/v1/audio/convert/voices (with vc_key when it is set), as ttsVoices does the
// TTS endpoint's: cached for catalogTTL; a 404/405/501 is no list (not stale); any other failure serves the last good
// list, or none, marked stale.
func (c *catalog) vcVoices(ctx context.Context, ep VCEndpoint) voiceList {
	v, wasStale, err := c.getOrLast(vcVoicesCacheKey, func() (any, error) {
		raw, err := getVCVoices(ctx, ep)
		if err != nil {
			var status *httpStatusError
			if errors.As(err, &status) && status.noSuchEndpoint() {
				return voiceList{Voices: []VoiceChoice{}}, nil
			}
			return nil, err
		}
		return parseTTSVoices(raw, "")
	})
	if err != nil && v == nil {
		return stale(voiceList{Voices: []VoiceChoice{}})
	}
	list := v.(voiceList)
	if wasStale {
		return stale(list)
	}
	return list
}

func getVCVoices(ctx context.Context, ep VCEndpoint) ([]byte, error) {
	u, err := url.Parse(ep.VoicesURL())
	if err != nil {
		return nil, errors.New("the voice converter's voices address does not parse")
	}
	ctx, cancel := context.WithTimeout(ctx, ttsVoicesTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.VoicesURL(), nil)
	if err != nil {
		return nil, err
	}
	if key := ep.Key(); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := directClient.Do(req)
	if err != nil {
		return nil, scrubTTSKey(err, ep.Key())
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, &httpStatusError{path: u.Path, status: res.StatusCode, body: clipRunes(string(raw), 200)}
	}
	return raw, nil
}
