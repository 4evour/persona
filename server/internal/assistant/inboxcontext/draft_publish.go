package inboxcontext

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

type draftPublishKey struct{}

type draftPublishOpt struct {
	fallbackText string
}

// WithDraftPublish marks a draft request to publish a confirmable SuggestReply card on the inbox item
// (reusing the existing phone/web confirm path) even when reply-policy mirroring is off. fallbackText,
// when non-empty, is used if no instruction was given or no draft model is configured.
func WithDraftPublish(ctx context.Context, fallbackText string) context.Context {
	return context.WithValue(ctx, draftPublishKey{}, draftPublishOpt{fallbackText: strings.TrimSpace(fallbackText)})
}

// DraftPublish reports whether ctx asks to publish a confirmable reply suggestion card, and any fallback text.
func DraftPublish(ctx context.Context) (publish bool, fallbackText string) {
	v, ok := ctx.Value(draftPublishKey{}).(draftPublishOpt)
	return ok, v.fallbackText
}

// DecodeDraftRequest decodes POST /api/v1/inbox/{id}/draft's JSON body.
func DecodeDraftRequest(r io.Reader) (instruction, text string, publish bool) {
	var in struct {
		Instruction       string `json:"instruction"`
		Text              string `json:"text"`
		PublishSuggestion bool   `json:"publish_suggestion"`
	}
	_ = json.NewDecoder(r).Decode(&in)
	return in.Instruction, strings.TrimSpace(in.Text), in.PublishSuggestion
}

// DraftRequestContext decodes POST /api/v1/inbox/{id}/draft's body and attaches publish-suggestion options to ctx.
func DraftRequestContext(ctx context.Context, r io.Reader) (context.Context, string) {
	instruction, draftText, publish := DecodeDraftRequest(r)
	if publish {
		ctx = WithDraftPublish(ctx, draftText)
	}
	return ctx, instruction
}

// WriteDraftSuccess writes POST /api/v1/inbox/{id}/draft's JSON response with an optional suggestion_version.
func WriteDraftSuccess(w http.ResponseWriter, text string, version int) {
	apierr.WriteJSON(w, struct {
		Text              string `json:"text"`
		SuggestionVersion int    `json:"suggestion_version,omitempty"`
	}{Text: text, SuggestionVersion: version})
}

// WriteDraftQuickError writes the mapped HTTP error response for POST /api/v1/inbox/{id}/draft.
func WriteDraftQuickError(w http.ResponseWriter, err error, noItem, policyDenied, stale, unconfigured, withheld, policyBlocked bool, unconfiguredErr error) {
	status, code := DraftQuickHTTPStatus(noItem, policyDenied, stale, unconfigured, withheld, policyBlocked)
	if code == assistantwire.CodeModelUnavailable {
		apierr.WriteCode(w, status, code, unconfiguredErr)
	} else if code != "" {
		apierr.WriteCode(w, status, code, err)
	} else {
		apierr.Write(w, status, err)
	}
}

// CompleteOrFallbackDraft executes model completion for on-demand drafting, or uses the caller's fallback text
// when publish_suggestion is set and either no instruction was given or no draft model is configured.
func CompleteOrFallbackDraft(ctx context.Context, trimmedInstruction string, rewrite bool, complete func() (string, error), isUnconfigured func(error) bool) (string, error) {
	publish, fallback := DraftPublish(ctx)
	if publish && trimmedInstruction == "" && fallback != "" && !rewrite {
		return fallback, nil
	}
	text, err := complete()
	if err != nil && publish && fallback != "" && isUnconfigured(err) {
		return fallback, nil
	}
	return text, err
}

// AIVisibleFilterConfig loads the live inbox visibility config when aiVisible is requested, writing 503 on failure.
func AIVisibleFilterConfig(w http.ResponseWriter, ctx context.Context, aiVisible bool, load func(context.Context) (*assistantwire.InboxVisibilityConfig, error), unavailErr error) (*assistantwire.InboxVisibilityConfig, bool) {
	if !aiVisible {
		return nil, true
	}
	cfg, err := load(ctx)
	if err != nil {
		apierr.WriteCode(w, http.StatusServiceUnavailable, assistantwire.CodeInboxUnavailable, unavailErr)
		return nil, false
	}
	return cfg, true
}
