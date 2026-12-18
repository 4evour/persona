package requestrole

import "context"

// The outward mark is the not-owner mark's stricter sibling: a tool call from a conversation that reads none of the
// private parts of the owner's data (docs/assistant/knowledge.md "Who reads the private parts"), one that writes to
// other people or a private-DM visitor's. The assistant's root package tells which from the conversation's origin
// (outward_reader.go) and marks the call; the tools then leave those parts out.

type outwardKey struct{}

// WithOutward is ctx marked as that of a tool call from such a conversation.
func WithOutward(ctx context.Context) context.Context {
	return context.WithValue(ctx, outwardKey{}, true)
}

// Outward says whether ctx is that of a tool call from such a conversation (WithOutward).
func Outward(ctx context.Context) bool {
	v, _ := ctx.Value(outwardKey{}).(bool)
	return v
}
