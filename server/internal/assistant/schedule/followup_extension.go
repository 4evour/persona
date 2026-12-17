package schedule

import (
	"context"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/proto"
)

// extensionFollowupVisibility holds the root Service's space, conversation and to-do visibility predicates,
// wired by schedule_wire.go without widening schedule.Host.
type extensionFollowupVisibility struct {
	spaceHidden       func(ctx context.Context, space string) bool
	todosHidden       func(ctx context.Context, ids []string) (map[string]bool, error)
	notedSpaces       func(ctx context.Context, ids []string) map[string]string
	conversationSpace func(ctx context.Context, id string) (string, bool)
	hideConversation  func(ctx context.Context, c proto.Session) bool
}

// extensionFollowup is the narrow read-only projection returned by GET /api/v1/assistant/followups to extension
// callers: only scheduling metadata (never prompt, space, session_id, cwd, delivery, start_grant, or todo_id).
type extensionFollowup struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	At      time.Time `json:"at,omitempty"`
	NextRun time.Time `json:"next_run,omitempty"`
	Enabled bool      `json:"enabled"`
}

func (c *Component) extensionSpaceHidden(ctx context.Context, space string) bool {
	space = strings.TrimSpace(space)
	if space == "" {
		return false
	}
	if space == identity.SpaceHealth {
		return true
	}
	if c.extVis.spaceHidden == nil {
		return true // fail closed when visibility checks are not wired
	}
	return c.extVis.spaceHidden(ctx, space)
}

func (c *Component) extensionFollowups(ctx context.Context, list []Task) []extensionFollowup {
	out := make([]extensionFollowup, 0, len(list))
	if len(list) == 0 {
		return out
	}
	var todoIDs []string
	seenTodo := map[string]bool{}
	var convIDs []string
	seenConv := map[string]bool{}
	for _, t := range list {
		if t.TodoID != "" && !seenTodo[t.TodoID] {
			seenTodo[t.TodoID] = true
			todoIDs = append(todoIDs, t.TodoID)
		}
		for _, sid := range []string{t.SessionID, t.RunSessionID} {
			if sid != "" && !seenConv[sid] {
				seenConv[sid] = true
				convIDs = append(convIDs, sid)
			}
		}
	}
	var hiddenTodos map[string]bool
	todosFailClosed := false
	if len(todoIDs) > 0 {
		if c.extVis.todosHidden == nil {
			todosFailClosed = true
		} else if h, err := c.extVis.todosHidden(ctx, todoIDs); err != nil {
			todosFailClosed = true
		} else {
			hiddenTodos = h
		}
	}
	var noted map[string]string
	if len(convIDs) > 0 && c.extVis.notedSpaces != nil {
		noted = c.extVis.notedSpaces(ctx, convIDs)
	}
	mainID, mainOK := c.host.KnownMain(ctx)
	convHidden := func(machine, sid string) bool {
		if sid == "" {
			return false
		}
		if sp, ok := noted[sid]; ok && c.extensionSpaceHidden(ctx, sp) {
			return true
		}
		if machine != "" {
			if sess, ok := c.host.Session(ctx, machine, sid); ok {
				if c.extensionSpaceHidden(ctx, sess.Space) || c.extensionSpaceHidden(ctx, identity.SpaceAt(sess.Cwd)) {
					return true
				}
				if c.extVis.hideConversation != nil && c.extVis.hideConversation(ctx, sess) {
					return true
				}
				return false
			}
		}
		if mainOK && sid == mainID {
			return false
		}
		if c.extVis.conversationSpace == nil {
			return true
		}
		sp, known := c.extVis.conversationSpace(ctx, sid)
		return !known || c.extensionSpaceHidden(ctx, sp)
	}
	for _, t := range list {
		if t.WorkoutID != "" || c.extensionSpaceHidden(ctx, t.Space) || c.extensionSpaceHidden(ctx, identity.SpaceAt(t.Cwd)) {
			continue
		}
		if t.TodoID != "" && (todosFailClosed || hiddenTodos[t.TodoID]) {
			continue
		}
		if convHidden(t.MachineID, t.SessionID) || convHidden(t.RunMachineID, t.RunSessionID) {
			continue
		}
		out = append(out, extensionFollowup{
			ID:      t.ID,
			Title:   t.Title,
			At:      t.At,
			NextRun: t.NextRun,
			Enabled: t.Enabled,
		})
	}
	return out
}
