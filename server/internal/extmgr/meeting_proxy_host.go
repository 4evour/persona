package extmgr

import (
	"context"
	"strings"
)

// OwnerAliases returns the configured owner name and aliases from assistant settings so meetingbot
// can pass them to continuous voice calls for owner-asked suppression.
func (a larkMeetingHost) OwnerAliases(ctx context.Context) (string, []string) {
	if a.h == nil {
		return "", nil
	}
	owner := strings.TrimSpace(a.h.ownerName())
	var aliases []string
	if a.h.store != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		readCtx := ctx
		var cancel context.CancelFunc
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			readCtx, cancel = context.WithTimeout(ctx, botSettingsReadTimeout)
			defer cancel()
		}
		var stored struct {
			OwnerAliases []string `json:"owner_aliases,omitempty"`
		}
		if ok, err := a.h.store.Setting(readCtx, "assistant", &stored); err == nil && ok {
			for _, raw := range stored.OwnerAliases {
				if s := strings.TrimSpace(raw); s != "" {
					aliases = append(aliases, s)
				}
			}
		}
	}
	return owner, aliases
}
