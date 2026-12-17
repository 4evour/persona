package voice

import (
	"bytes"
	"testing"
	"time"
)

// The voice conversion bridge against an in-process converter and a fake clock (vc_fake_test.go): what a call gets
// back of its upstream's audio, against docs/assistant/voice.md "Voice conversion".

// vcFrame is one 20 ms frame at 24 kHz, in samples.
const vcFrame = 480

// sameAudio fails t with the first sample where got and want differ.
func sameAudio(t *testing.T, what string, got, want []byte) {
	t.Helper()
	if bytes.Equal(got, want) {
		return
	}
	i := 0
	for i < min(len(got), len(want)) && got[i] == want[i] {
		i++
	}
	t.Fatalf("%s: %d bytes, want %d; first difference at sample %d", what, len(got), len(want), i/2)
}

// A marked reply comes back converted, as 20 ms frames between its start and its end; the converter is told the voice,
// rate and block size, and gets the key. A reply the call does not mark ends after a quiet idleEnd, which flushes it.
func TestVCBridgeConvertsAReply(t *testing.T) {
	fc := newFakeConverter(t, true)
	h := newVCHarness(t, fc.url(), "vk", nil)
	h.b.Reply()
	for p := int64(0); p < 4800; p += 1200 {
		h.b.Audio(vcSrc(p, 1200))
	}
	h.b.End()
	sameAudio(t, "the reply", h.reply(), vcConv(0, 4800))
	fc.mu.Lock()
	conn := fc.conns[0]
	fc.mu.Unlock()
	if m := conn.next(t, "start").m; m["voice"] != "hero" || m["rate"] != float64(24000) || m["block_ms"] != float64(vcBlockMS) {
		t.Fatalf("start: %v", m)
	}
	if got := fc.header(0).Get("Authorization"); got != "Bearer vk" {
		t.Fatalf("authorization %q", got)
	}
	if m := conn.next(t, "end").m; m["reply"] != float64(1) {
		t.Fatalf("end: %v", m)
	}

	// An unmarked reply: its last frame waits for more until the quiet ends it.
	h.b.Audio(vcSrc(4800, 1000))
	got := h.frames(1)
	h.clock.Advance(vcIdleEnd - time.Millisecond)
	if !h.b.Active() {
		t.Fatal("the unmarked reply ended before its quiet")
	}
	h.clock.Advance(time.Millisecond)
	got = append(got, h.frames(2)...)
	sameAudio(t, "the unmarked reply", got, vcPad(vcConv(4800, 1000), vcFrame*2))
	if h.failed() != 0 || h.logged("voice_convert_fallback") {
		t.Fatalf("a fallback: failed %d, logs %q", h.failed(), h.logs)
	}
}

// A barge-in clears the converter with a new generation; what it still sends of the old one (in flight) and the frame
// held back are never played: the next thing the call gets is the next reply, converted.
func TestVCBridgeClearDropsTheOldReply(t *testing.T) {
	fc := newFakeConverter(t, false)
	h := newVCHarness(t, fc.url(), "", nil)
	h.b.Reply()
	h.b.Audio(vcSrc(0, 9600))
	conn := fc.conn(t)
	conn.samples(t, 9600)
	conn.emit(4800)
	if e := h.next(); !e.start {
		t.Fatalf("first: %+v", e)
	}
	sameAudio(t, "before the barge-in", h.frames(9), vcConv(0, 9*vcFrame))

	h.clear()
	if m := conn.next(t, "clear").m; m["gen"] != float64(1) {
		t.Fatalf("clear: %v", m)
	}
	conn.raw(0, 4800, vcSrc(4800, 4800)) // the old generation's tail, still on its way
	h.b.Reply()
	h.b.Audio(vcSrc(9600, 2400))
	conn.samples(t, 2400)
	conn.emit(2400)
	h.b.End()
	if m := conn.next(t, "end").m; m["reply"] != float64(2) {
		t.Fatalf("end: %v", m)
	}
	conn.text(map[string]any{"type": "ended", "reply": 2})
	sameAudio(t, "after the barge-in", h.reply(), vcConv(9600, 2400))
	select {
	case e := <-h.events:
		t.Fatalf("more after the reply: %+v", e)
	default:
	}
}

// Each way conversion fails mid-reply plays the rest of the reply as its original audio from the position played: the
// frame converted audio was held back for crosses into the original, and nothing is played twice or left out.
func TestVCBridgeFallsBackWhereItWas(t *testing.T) {
	const total, converted = 24000, 7200 // a second of source, 300 ms of it converted
	const played = converted - vcFrame   // what went out: the last converted frame is held back
	want := append(vcConv(0, played), vcCrossed(vcConv(played, vcFrame), vcSrc(played, vcFrame), vcFrame)...)
	want = append(want, vcSrc(played+vcFrame, total-played-vcFrame)...)
	for _, tc := range []struct {
		name, why string
		fail      func(t *testing.T, h *vcHarness, conn *fcConn)
	}{
		{"behind", vcWhyBehind, func(t *testing.T, h *vcHarness, _ *fcConn) {
			// The source came at once: position 6720 would have played 280 ms in, so a second late is 1.28 s in.
			h.clock.Advance(1279 * time.Millisecond)
			if h.headOriginal() {
				t.Fatal("it fell back before converted audio was a second behind")
			}
			h.clock.Advance(time.Millisecond)
		}},
		{"dropped", vcWhyDropped, func(_ *testing.T, _ *vcHarness, conn *fcConn) { _ = conn.c.CloseNow() }},
		{"error", vcWhyError, func(_ *testing.T, _ *vcHarness, conn *fcConn) {
			conn.text(map[string]any{"type": "error", "code": "overloaded", "message": "too many streams"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeConverter(t, false)
			h := newVCHarness(t, fc.url(), "", nil)
			h.b.Reply()
			h.b.Audio(vcSrc(0, total))
			h.b.End()
			conn := fc.conn(t)
			conn.samples(t, total)
			conn.emit(converted)
			if e := h.next(); !e.start {
				t.Fatalf("first: %+v", e)
			}
			got := h.frames(played / vcFrame)
			tc.fail(t, h, conn)
			for e := h.next(); !e.end; e = h.next() {
				got = append(got, e.frame...)
			}
			sameAudio(t, "the reply", got, want)
			if h.failed() != 1 || !h.logged("voice_convert_fallback: reason "+tc.why) {
				t.Fatalf("failed %d, logs %q", h.failed(), h.logs)
			}
		})
	}
}

// A reply with no converted audio at all plays its original audio from its start: the converter cannot be reached, or
// says nothing within firstAudio of when the reply would have begun to play.
func TestVCBridgeFallsBackWithoutConvertedAudio(t *testing.T) {
	t.Run("first_audio", func(t *testing.T) {
		fc := newFakeConverter(t, false)
		h := newVCHarness(t, fc.url(), "", nil)
		h.b.Reply()
		h.b.Audio(vcSrc(0, 4800))
		h.b.End()
		fc.conn(t).samples(t, 4800)
		h.clock.Advance(vcFirstAudioMost - time.Millisecond)
		if h.headOriginal() {
			t.Fatal("it fell back before firstAudio")
		}
		h.clock.Advance(time.Millisecond)
		sameAudio(t, "the reply", h.reply(), vcSrc(0, 4800))
		if h.failed() != 1 || !h.logged("voice_convert_fallback: reason "+vcWhyFirstAudio) {
			t.Fatalf("failed %d, logs %q", h.failed(), h.logs)
		}
	})
	t.Run("connect", func(t *testing.T) {
		h := newVCHarness(t, closedURL(t), "", nil)
		h.b.Reply()
		h.b.Audio(vcSrc(0, 4800))
		h.b.End()
		sameAudio(t, "the reply", h.reply(), vcSrc(0, 4800))
		if h.failed() != 1 || !h.logged("voice_convert_fallback: reason "+vcWhyConnect) {
			t.Fatalf("failed %d, logs %q", h.failed(), h.logs)
		}
	})
}

// Three replies in a row that fall back pause conversion for breakFor: replies then play their original audio
// without the converter being dialed; after the window the next reply is converted again, which starts the count over.
func TestVCBreakerOpensAfterThreeAndClosesAfterItsWindow(t *testing.T) {
	fc := newFakeConverter(t, false)
	fc.set(false, true) // every start is answered with an error
	h := newVCHarness(t, fc.url(), "", nil)
	at := int64(0)
	say := func() []byte {
		t.Helper()
		h.b.Reply()
		h.b.Audio(vcSrc(at, vcFrame*2))
		h.b.End()
		at += vcFrame * 2
		return h.reply()
	}
	for i := 1; i <= vcBreakAfter; i++ {
		from := at
		sameAudio(t, "a failed reply", say(), vcSrc(from, vcFrame*2))
		if fc.connCount() != i || h.failed() != i {
			t.Fatalf("reply %d: %d connections, %d failed", i, fc.connCount(), h.failed())
		}
	}
	if !h.logged("conversion pauses for 5m0s after 3 replies in a row") {
		t.Fatalf("logs %q", h.logs)
	}
	for _, step := range []time.Duration{0, vcBreakFor - time.Second} {
		h.clock.Advance(step)
		from := at
		sameAudio(t, "a reply while paused", say(), vcSrc(from, vcFrame*2))
		if fc.connCount() != vcBreakAfter {
			t.Fatalf("the converter was dialed while paused: %d connections", fc.connCount())
		}
	}
	h.clock.Advance(time.Second)
	fc.set(true, false)
	from := at
	sameAudio(t, "the reply after the window", say(), vcConv(from, vcFrame*2))
	if fc.connCount() != vcBreakAfter+1 || h.failed() != 0 {
		t.Fatalf("%d connections, %d failed", fc.connCount(), h.failed())
	}
}
