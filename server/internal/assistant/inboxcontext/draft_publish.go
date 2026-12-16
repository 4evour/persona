package inboxcontext

import (
	"context"
	"encoding/json"
	"io"
	"strings"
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
