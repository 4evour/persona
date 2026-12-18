package autonomy

import (
	"context"

	"github.com/nwverse/persona/server/internal/assistant/autonomy/taint"
	"github.com/nwverse/persona/server/internal/proto"
)

// The external-data taint engine lives in package taint; Engine embeds its Tracker. These forward the package's
// functions for callers outside autonomy.

// WithExternalDataTurnContext marks ctx as executing inside an untrusted external-data turn.
func WithExternalDataTurnContext(ctx context.Context) context.Context {
	return taint.WithExternalDataTurnContext(ctx)
}

// IsExternalDataTurnContext reports whether ctx was tagged as an untrusted external-data turn.
func IsExternalDataTurnContext(ctx context.Context) bool { return taint.IsExternalDataTurnContext(ctx) }

// MarkIndirectCtx returns ctx tagged as an indirect external-data turn when indirect is true.
func MarkIndirectCtx(ctx context.Context, indirect bool) context.Context {
	return taint.MarkIndirectCtx(ctx, indirect)
}

// DetectExternalDataTurn is the reason a dispatched turn's text, MessageSource and meeting flag show untrusted
// third-party content, or "" (taint.DetectExternalDataTurn).
func DetectExternalDataTurn(text string, source *proto.MessageSource, isMeeting bool) string {
	return taint.DetectExternalDataTurn(text, source, isMeeting)
}
