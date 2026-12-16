package voice

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
)

// modeSpeak is start.mode for a one-shot read-aloud synthesis over /ws (used by server-side meetingbot relay
// via its existing DialVoice WebSocket connection without adding extension-specific HTTP glue to extmgr).
const modeSpeak = "speak"

// runSpeakWS serves a one-shot mode:"speak" start frame over the call WebSocket, reusing speech.serve.
func (c *conversation) runSpeakWS(s *startFrame) error {
	full := c.role == "" || c.role == roleFull
	if !full {
		return &codedError{code: codeTargetForbidden, msg: "forbidden"}
	}
	text := strings.TrimSpace(s.Text)
	n := utf8.RuneCountInString(text)
	if n == 0 || n > speakMostRunes {
		return errors.New("speak text is empty or too long")
	}
	lang := c.language()
	textLang := strings.TrimSpace(s.Lang)
	if textLang != "" && !langTag.MatchString(textLang) {
		textLang = ""
	}
	sp := &speech{pl: c.pl, id: c.pl.speaks.Add(1), began: c.log.opened, runes: n, voice: s.Voice}
	instructions := prompts.RenderVoiceReadAloud(prompts.VoiceReadAloud{
		Lang:      string(lang),
		Owner:     c.pl.cfg.Owner,
		Assistant: c.pl.assistantName(c.ctx, lang),
		TextLang:  textLang,
	})
	req, err := http.NewRequestWithContext(c.ctx, http.MethodPost, "http://voice/speak", nil)
	if err != nil {
		return err
	}
	if lang != "" {
		req.Header.Set("X-Persona-Lang", string(i18n.Resolve(string(lang))))
	}
	w := &wsSpeakWriter{c: c, hdr: make(http.Header)}
	sp.serve(w, req, s.Model, text, instructions)
	if w.status != 0 && w.status != http.StatusOK {
		var body struct {
			Code  string `json:"code"`
			Error string `json:"error"`
		}
		_ = json.Unmarshal(w.errBuf.Bytes(), &body)
		return &codedError{code: firstNonEmpty(body.Code, codeUpstreamFailed), msg: firstNonEmpty(body.Error, "speak failed")}
	}
	if w.sentReady {
		c.sendApp(map[string]any{"type": "reply", "state": "end"})
	}
	return nil
}

type wsSpeakWriter struct {
	c         *conversation
	hdr       http.Header
	status    int
	sentReady bool
	errBuf    bytes.Buffer
}

func (w *wsSpeakWriter) Header() http.Header { return w.hdr }

func (w *wsSpeakWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *wsSpeakWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status != http.StatusOK {
		return w.errBuf.Write(p)
	}
	if !w.sentReady {
		w.sentReady = true
		rate := 24000
		if raw := strings.TrimSpace(w.hdr.Get(headerAudioRate)); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
				rate = parsed
			}
		}
		w.c.sendApp(map[string]any{"type": "ready", "protocol": 2, "output_rate": rate})
	}
	cp := append([]byte(nil), p...)
	select {
	case w.c.out <- outFrame{audio: cp}:
		return len(p), nil
	case <-w.c.ctx.Done():
		return 0, w.c.ctx.Err()
	}
}

func (w *wsSpeakWriter) Flush() {}
