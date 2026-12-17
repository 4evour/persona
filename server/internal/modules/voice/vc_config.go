package voice

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// How the assistant's voice in a call is made (voice_output, #34065, docs/assistant/voice.md "Voice conversion").
const (
	// VoiceOutputOriginal: the realtime service's own audio.
	VoiceOutputOriginal = "original"
	// VoiceOutputTTS: the realtime service writes text only and the streaming TTS bridge speaks it (tts_call.go).
	VoiceOutputTTS = "tts"
	// VoiceOutputConvert: the realtime service's audio goes through the voice converter at vc_url, which returns the
	// same speech in the character's voice (vc_bridge.go, vc_call.go).
	VoiceOutputConvert = "convert"

	WarnVCURL            = "vc_url"              // vc_url is not a valid http(s) URL: voice conversion is off
	WarnVCSourceVoice    = "vc_source_voice"     // vc_source_voice is not a valid voice id: the service's default voice
	WarnVoiceOutput      = "voice_output"        // voice_output is none of original, tts, convert: the automatic choice
	WarnVoiceOutputNoTTS = "voice_output_no_tts" // voice_output tts with no valid tts_url (global or a provider's): the original voice
	WarnVoiceOutputNoVC  = "voice_output_no_vc"  // voice_output convert without a valid vc_url: the original voice
)

const (
	vcConvertSuffix = "/v1/audio/convert"
	vcVoicesSuffix  = "/v1/audio/convert/voices"
)

// VCEndpoint is the resolved voice converter (vc_url, vc_key). The zero value is none (Configured false).
type VCEndpoint struct {
	convertURL string
	voicesURL  string
	key        string
}

// Configured reports whether a voice converter is configured.
func (e VCEndpoint) Configured() bool { return e.convertURL != "" }

// ConvertURL is the converter's WebSocket, ws(s)://…/v1/audio/convert.
func (e VCEndpoint) ConvertURL() string { return e.convertURL }

// VoicesURL is the converter's voice list, http(s)://…/v1/audio/convert/voices.
func (e VCEndpoint) VoicesURL() string { return e.voicesURL }

// Key is the optional Bearer token sent to the converter only (empty when unset).
func (e VCEndpoint) Key() string { return e.key }

// VC returns the resolved voice converter, or the zero VCEndpoint when none is configured.
func (c *Config) VC() VCEndpoint {
	if c == nil {
		return VCEndpoint{}
	}
	if c.vc.Configured() {
		return c.vc
	}
	conv, voices, ok := DeriveVCURLs(c.VCURL)
	if !ok {
		return VCEndpoint{}
	}
	return VCEndpoint{convertURL: conv, voicesURL: voices, key: strings.TrimSpace(c.VCKey)}
}

// CallVoiceOutput is CallVoiceOutputFor with no provider in particular (its TTS the global tts_url).
func (c *Config) CallVoiceOutput() string { return c.CallVoiceOutputFor(nil) }

// CallVoiceOutputFor is how the voice of a call on provider p (nil: none in particular) is made, its TTS the one p
// resolves (TTSFor; whether it has one, hasTTSFor, never reads p's credential): voice_output when what it needs is set, else the original voice; unset, TTS when there is one and
// the original voice otherwise (as before voice_output). A pipeline upstream has no voice of its own: TTS when there is
// one, never conversion. Dictation is neither (callVoiceOutput).
func (c *Config) CallVoiceOutputFor(p *Provider) string {
	if c == nil {
		return VoiceOutputOriginal
	}
	hasTTS := c.hasTTSFor(p)
	mode := strings.TrimSpace(c.VoiceOutput)
	if p != nil && p.Dialect == DialectPipeline {
		mode = ""
	}
	switch mode {
	case VoiceOutputOriginal:
		return VoiceOutputOriginal
	case VoiceOutputTTS:
		if hasTTS {
			return VoiceOutputTTS
		}
		return VoiceOutputOriginal
	case VoiceOutputConvert:
		if c.VC().Configured() {
			return VoiceOutputConvert
		}
		return VoiceOutputOriginal
	}
	if hasTTS {
		return VoiceOutputTTS
	}
	return VoiceOutputOriginal
}

// DeriveVCURLs resolves a configured vc_url (an http/https base URL or a full …/v1/audio/convert URL) into the
// converter's WebSocket (ws/wss) and its voice list (http/https). ok is false for an empty or malformed URL.
func DeriveVCURLs(raw string) (convertURL, voicesURL string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	scheme := strings.ToLower(u.Scheme)
	wsScheme := "ws"
	switch scheme {
	case "http":
	case "https":
		wsScheme = "wss"
	default:
		return "", "", false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", "", false
		}
	}
	base := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), vcConvertSuffix)
	return wsScheme + "://" + u.Host + base + vcConvertSuffix, scheme + "://" + u.Host + base + vcVoicesSuffix, true
}

// validateVC normalizes and validates voice_output, vc_url and vc_key on c (after validateTTS). A bad vc_url turns
// conversion off with WarnVCURL; a mode whose address is missing plays the original voice with a warning; neither
// stops the extension.
func (c *Config) validateVC() {
	c.VCURL = strings.TrimSpace(c.VCURL)
	c.VCKey = strings.TrimSpace(c.VCKey)
	c.VoiceOutput = strings.TrimSpace(c.VoiceOutput)
	if c.VCSourceVoice = strings.TrimSpace(c.VCSourceVoice); c.VCSourceVoice != "" && !voicePattern.MatchString(c.VCSourceVoice) {
		c.Warnings = append(c.Warnings, WarnVCSourceVoice)
		c.VCSourceVoice = ""
	}
	c.vc = VCEndpoint{}
	if conv, voices, ok := DeriveVCURLs(c.VCURL); ok {
		c.vc = VCEndpoint{convertURL: conv, voicesURL: voices, key: c.VCKey}
	} else {
		if c.VCURL != "" {
			c.Warnings = append(c.Warnings, WarnVCURL)
		}
		c.VCURL, c.VCKey = "", ""
	}
	switch c.VoiceOutput {
	case "", VoiceOutputOriginal:
	case VoiceOutputTTS:
		if !c.HasTTS() && !slices.ContainsFunc(c.Providers, func(p Provider) bool { return c.hasTTSFor(&p) }) {
			c.Warnings = append(c.Warnings, WarnVoiceOutputNoTTS) // no TTS for any provider
		}
	case VoiceOutputConvert:
		if !c.vc.Configured() {
			c.Warnings = append(c.Warnings, WarnVoiceOutputNoVC)
		}
	default:
		c.Warnings = append(c.Warnings, WarnVoiceOutput)
		c.VoiceOutput = ""
	}
}
