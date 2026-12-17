package voice

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// The conversion bridge against a converter that does not keep to the wire (docs/assistant/voice.md "Voice
// conversion"): audio at positions it was not sent, chunks longer than their source, short replies, a rate of its own,
// a delay it declares that no call could wait for, a start it never answers; and the breaker's window ending in a
// quiet call. In-process converter and fake clock as in vc_bridge_test.go.

// vcTone is n samples of one value.
func vcTone(v int16, n int) []byte {
	out := make([]byte, 0, n*2)
	for range n {
		out = binary.LittleEndian.AppendUint16(out, uint16(v))
	}
	return out
}

// Audio at a position the converter was not sent is dropped, and never moves where the converted audio is: what it sends
// for the source it had still plays, in this reply and the next.
func TestVCBridgeDropsAudioAtAPositionNotSent(t *testing.T) {
	t.Run("past what was sent", func(t *testing.T) {
		fc := newFakeConverter(t, false)
		h := newVCHarness(t, fc.url(), "", nil)
		h.b.Reply()
		h.b.Audio(vcSrc(0, 4800))
		h.b.End()
		conn := fc.conn(t)
		conn.samples(t, 4800)
		end := conn.next(t, "end").m["reply"]
		conn.raw(0, 1_000_000, vcSrc(0, 480))
		conn.raw(0, 0, vcSrc(0, 4800))
		conn.text(map[string]any{"type": "ended", "reply": end})
		sameAudio(t, "the reply", h.reply(), vcConv(0, 4800))

		h.b.Reply()
		h.b.Audio(vcSrc(4800, 960))
		h.b.End()
		conn.samples(t, 960)
		end = conn.next(t, "end").m["reply"]
		conn.raw(0, 4800, vcSrc(4800, 960))
		conn.text(map[string]any{"type": "ended", "reply": end})
		sameAudio(t, "the next reply", h.reply(), vcConv(4800, 960))
		if h.failed() != 0 {
			t.Fatalf("failed %d: %q", h.failed(), h.logs)
		}
	})
	t.Run("a position past int64, among frames that do not parse", func(t *testing.T) {
		fc := newFakeConverter(t, false)
		h := newVCHarness(t, fc.url(), "", nil)
		h.b.Reply()
		h.b.Audio(vcSrc(0, 4800))
		h.b.End()
		conn := fc.conn(t)
		conn.samples(t, 4800)
		end := conn.next(t, "end").m["reply"]
		conn.raw(0, 0, vcSrc(0, 480))
		_ = conn.c.Write(context.Background(), websocket.MessageBinary, []byte{1, 2, 3})
		_ = conn.c.Write(context.Background(), websocket.MessageText, []byte(`{not json`))
		conn.text(map[string]any{"type": "bogus"})
		conn.out(0, 1<<63, vcTone(22222, 480))
		conn.raw(0, 480, vcSrc(480, 4320))
		conn.text(map[string]any{"type": "ended", "reply": end})
		sameAudio(t, "the reply", h.reply(), vcConv(0, 4800))
	})
}

// A chunk longer than the source it was sent for is cut at that source's end: the extra (a padded block) never plays
// at the start of the next reply.
func TestVCBridgeCutsAChunkLongerThanItsSource(t *testing.T) {
	fc := newFakeConverter(t, false)
	h := newVCHarness(t, fc.url(), "", nil)
	h.b.Reply()
	h.b.Audio(vcSrc(0, 960))
	h.b.End()
	conn := fc.conn(t)
	conn.samples(t, 960)
	end := conn.next(t, "end").m["reply"]
	conn.out(0, 0, append(vcConv(0, 960), vcTone(29999, 480)...))
	conn.text(map[string]any{"type": "ended", "reply": end})
	sameAudio(t, "the reply", h.reply(), vcConv(0, 960))

	h.b.Reply()
	h.b.Audio(vcSrc(960, 960))
	h.b.End()
	conn.samples(t, 960)
	end = conn.next(t, "end").m["reply"]
	conn.raw(0, 960, vcSrc(960, 960))
	conn.text(map[string]any{"type": "ended", "reply": end})
	sameAudio(t, "the next reply", h.reply(), vcConv(960, 960))
}

// A reply whose converted audio came short has its tail filled from the source; a gap at the start of the next reply's
// converted audio is filled from that reply's source too, not with silence.
func TestVCBridgeFillsAGapAfterAShortReply(t *testing.T) {
	fc := newFakeConverter(t, false)
	h := newVCHarness(t, fc.url(), "", nil)
	h.b.Reply()
	h.b.Audio(vcSrc(0, 4800))
	h.b.End()
	conn := fc.conn(t)
	conn.samples(t, 4800)
	conn.emit(4320)
	conn.text(map[string]any{"type": "ended", "reply": conn.next(t, "end").m["reply"]})
	sameAudio(t, "the short reply", h.reply(), append(vcConv(0, 4320), vcSrc(4320, 480)...))

	h.b.Reply()
	h.b.Audio(vcSrc(4800, 4800))
	h.b.End()
	conn.samples(t, 4800)
	end := conn.next(t, "end").m["reply"]
	conn.raw(0, 5280, vcSrc(5280, 4320))
	conn.raw(0, 4320, vcSrc(4320, 480)) // late, for what the source already played
	conn.text(map[string]any{"type": "ended", "reply": end})
	sameAudio(t, "the next reply", h.reply(), append(vcSrc(4800, 480), vcConv(5280, 4320)...))
}

// A converter speaking a rate of its own (22050 Hz for a 24 kHz call) has its chunks resampled as one stream: chunks
// that follow one another (100 ms of source each, 2205 samples back) play with no sample of the source between them,
// a chunk's length rounded by a sample still follows on, and only a real gap is filled from the source.
func TestVCBridgeResamplesChunksAsOneStream(t *testing.T) {
	const src, conv = 10000, -10000 // the source and the converted audio, told apart by their sign
	for _, tc := range []struct {
		name   string
		source int
		chunks []uint64 // positions of 2205-sample chunks
		want   []byte
	}{
		{"chunks that follow one another", 4800, []uint64{0, 2400}, vcTone(conv, 4800)},
		{"a chunk's length rounded", 4800, []uint64{0, 2401}, vcTone(conv, 4800)},
		{"a gap", 9600, []uint64{0, 2400, 7200},
			append(append(vcTone(conv, 4800), vcTone(src, 2400)...), vcTone(conv, 2400)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeConverter(t, false)
			fc.readyRate = 22050
			h := newVCHarness(t, fc.url(), "", nil)
			h.b.Reply()
			h.b.Audio(vcTone(src, tc.source))
			h.b.End()
			conn := fc.conn(t)
			conn.samples(t, tc.source)
			end := conn.next(t, "end").m["reply"]
			for _, pos := range tc.chunks {
				conn.out(0, pos, vcTone(conv, 2205))
			}
			conn.text(map[string]any{"type": "ended", "reply": end})
			sameAudio(t, "the reply", h.reply(), tc.want)
		})
	}
}

// The delay a converter declares is allowed for up to a cap a call can wait (2 s, plus the margin): one that declares a
// minute and sends nothing falls back then, not a minute later.
func TestVCBridgeCapsTheDelayTheConverterDeclares(t *testing.T) {
	fc := newFakeConverter(t, false)
	fc.latencyMS = 60_000
	h := newVCHarness(t, fc.url(), "", nil)
	h.b.Reply()
	h.b.Audio(vcSrc(0, 4800))
	h.b.End()
	fc.conn(t).samples(t, 4800) // its ready came before the source was sent
	h.clock.Advance(2*time.Second + vcLatencyMargin - time.Millisecond)
	if h.headOriginal() || h.logged("voice_convert_fallback") {
		t.Fatalf("it fell back within the delay allowed for: %q", h.logs)
	}
	h.clock.Advance(time.Millisecond)
	if !h.logged("voice_convert_fallback: reason " + vcWhyFirstAudio) {
		t.Fatalf("still waiting on a converter that declared a minute: %q", h.logs)
	}
	sameAudio(t, "the reply", h.reply(), vcSrc(0, 4800))
}

// A converter that takes the socket but never answers start is let go: the reply waiting on it falls back and the
// socket is closed, and a link dialed ahead of a reply is closed when its ready is overdue; the next reply dials again
// and is converted once the converter answers.
func TestVCBridgeLetsGoOfAConverterThatNeverSaysReady(t *testing.T) {
	recovers := func(t *testing.T, fc *fakeConverter, h *vcHarness, at int64) {
		t.Helper()
		fc.setSilent(false)
		fc.set(true, false)
		h.b.Reply()
		h.b.Audio(vcSrc(at, 960))
		h.b.End()
		fc.conn(t)
		sameAudio(t, "the next reply", h.reply(), vcConv(at, 960))
	}
	t.Run("a reply waiting", func(t *testing.T) {
		fc := newFakeConverter(t, false)
		fc.setSilent(true)
		h := newVCHarness(t, fc.url(), "", nil)
		h.b.Reply()
		h.b.Audio(vcSrc(0, 960))
		h.b.End()
		conn := fc.conn(t)
		conn.next(t, "start")
		h.clock.Advance(vcFirstAudioMost)
		sameAudio(t, "the reply", h.reply(), vcSrc(0, 960))
		conn.closed(t)
		recovers(t, fc, h, 960)
	})
	t.Run("a link dialed ahead", func(t *testing.T) {
		fc := newFakeConverter(t, false)
		fc.setSilent(true)
		h := newVCHarness(t, fc.url(), "", nil)
		h.b.Warm()
		conn := fc.conn(t)
		conn.next(t, "start")
		h.clock.Advance(vcDialMost)
		conn.closed(t)
		recovers(t, fc, h, 0)
	})
}

// When the breaker's window ends in a call with no reply under way, the converter is dialed then, so the first reply
// after it does not spend its first-audio time on a dial.
func TestVCBreakerDialsAsItsWindowEndsWithoutAReply(t *testing.T) {
	fc := newFakeConverter(t, false)
	fc.set(false, true) // every start is answered with an error
	h := newVCHarness(t, fc.url(), "", nil)
	at := int64(0)
	for range vcBreakAfter {
		h.b.Reply()
		h.b.Audio(vcSrc(at, 960))
		h.b.End()
		sameAudio(t, "a failed reply", h.reply(), vcSrc(at, 960))
		fc.conn(t)
		at += 960
	}
	fc.set(true, false)
	h.clock.Advance(vcBreakFor)
	fc.conn(t) // dialed with no reply under way
	h.b.Reply()
	h.b.Audio(vcSrc(at, 960))
	h.b.End()
	sameAudio(t, "the reply after the window", h.reply(), vcConv(at, 960))
	if fc.connCount() != vcBreakAfter+1 {
		t.Fatalf("%d connections", fc.connCount())
	}
}
