package convpins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

func Capabilities(req *http.Request, conditional bool) assistantwire.ConversationPinCapabilities {
	supported := conditional && requestrole.Full(req) && req.Header.Get(assistantwire.ExtensionHeader) == "" && req.Header.Get(assistantwire.ConversationPinsHeader) == "1"
	return assistantwire.ConversationPinCapabilities{ConversationPinsSupported: supported, ConversationPinsOrthogonal: supported, DirectionEndOpenTasks: true}
}

var ErrArchiveMain = i18n.Err("assistant-conversations.archive_main")
var ErrArchiveBackground = i18n.Err("assistant-conversations.archive_background_supervisor")

func ArchiveRoutes(handle func(string, http.HandlerFunc), valid func(string) bool, archive func(context.Context, string, bool) error) {
	for path, on := range map[string]bool{"archive": true, "unarchive": false} {
		handle("POST /api/v1/assistant/conversations/{id}/"+path, func(writer http.ResponseWriter, req *http.Request) {
			id := req.PathValue("id")
			if !valid(id) {
				apierr.Write(writer, http.StatusBadRequest, i18n.Err("assistant-conversation_delete.invalid"))
				return
			}
			err := archive(req.Context(), id, on)
			switch {
			case err == nil:
				apierr.WriteJSON(writer, map[string]any{"ok": true, "archived": on})
			case errors.Is(err, settings.ErrProfileConflict), errors.Is(err, ErrDeleted):
				writeError(writer, err)
			case errors.Is(err, ErrArchiveMain), errors.Is(err, ErrArchiveBackground):
				apierr.Write(writer, http.StatusBadRequest, err)
			default:
				apierr.Write(writer, http.StatusInternalServerError, err)
			}
		})
	}
}

func Register(handle func(string, http.HandlerFunc), manager string, valid func(string) bool, edit func(context.Context, Command) (assistantwire.ConversationPinReceipt, error)) {
	for pattern, command := range map[string]Command{
		assistantwire.RoutePinConversation:    {pin: true},
		assistantwire.RouteUnpinConversation:  {},
		assistantwire.RouteEndAndPinDirection: {pin: true, convert: true},
	} {
		handle(pattern, func(writer http.ResponseWriter, req *http.Request) {
			if !requestrole.Full(req) || req.Header.Get(assistantwire.ExtensionHeader) != "" {
				apierr.Write(writer, http.StatusForbidden, requestrole.ErrAnswerOnly)
				return
			}
			cmd := command
			cmd.id = strings.TrimSpace(req.PathValue("id"))
			if !valid(cmd.id) {
				apierr.Write(writer, http.StatusBadRequest, i18n.Err("assistant-conversation_delete.invalid"))
				return
			}
			if target := assistantwire.NamedManager(req); target != "" && target != manager || req.URL.Query().Get("space") != "" {
				apierr.Write(writer, http.StatusNotFound, ErrMissing)
				return
			}
			open := assistantwire.DirectionOpenTasksMain
			if cmd.convert {
				var err error
				if open, err = OpenTasks(writer, req); err != nil {
					apierr.Write(writer, http.StatusBadRequest, err)
					return
				}
				cmd.keep = open == assistantwire.DirectionOpenTasksKeep
			}
			receipt, err := edit(req.Context(), cmd)
			if err != nil {
				writeError(writer, err)
			} else if cmd.convert {
				apierr.WriteJSON(writer, assistantwire.EndAndPinReceipt{ConversationPinReceipt: receipt, Ended: true, OpenTasks: open})
			} else {
				apierr.WriteJSON(writer, receipt)
			}
		})
	}
}

func writeError(writer http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrMissing):
		apierr.Write(writer, http.StatusNotFound, err)
	case errors.Is(err, ErrDeleted):
		apierr.WriteCode(writer, http.StatusGone, "conversation_deleted", err)
	case errors.Is(err, ErrFull):
		apierr.WriteCode(writer, http.StatusConflict, "conversation_pin_limit", err)
	case errors.Is(err, ErrRole):
		apierr.WriteCode(writer, http.StatusConflict, "conversation_role_conflict", err)
	case errors.Is(err, ErrStale):
		apierr.WriteCode(writer, http.StatusConflict, "not_a_direction", err)
	case errors.Is(err, ErrArchived):
		apierr.WriteCode(writer, http.StatusConflict, "conversation_archived", err)
	case errors.Is(err, settings.ErrProfileConflict):
		apierr.WriteCode(writer, http.StatusConflict, "configuration_conflict", err)
	default:
		apierr.Write(writer, http.StatusServiceUnavailable, ErrUnavailable)
	}
}

// Directions serves make, start and end. end's bool is the owner's choice to keep the open tasks in the chat (OpenTasks).
func Directions[Leader any](handle func(string, http.HandlerFunc), makeDirection func(context.Context, string, string, string, string) (*Leader, error),
	end func(context.Context, string, bool) (bool, error), offer func(context.Context, string) (string, string, string, bool, error)) {
	for _, action := range []string{"make", "start", "end"} {
		handle("POST /api/v1/assistant/directions/{id}/"+action, func(writer http.ResponseWriter, req *http.Request) {
			if !requestrole.Full(req) {
				apierr.Write(writer, http.StatusForbidden, requestrole.ErrAnswerOnly)
				return
			}
			ctx, id := req.Context(), req.PathValue("id")
			if action == "end" {
				open, err := OpenTasks(writer, req)
				if err != nil {
					apierr.Write(writer, http.StatusBadRequest, err)
					return
				}
				ended, err := end(ctx, id, open == assistantwire.DirectionOpenTasksKeep)
				if err != nil {
					writeError(writer, err)
					return
				}
				apierr.WriteJSON(writer, assistantwire.DirectionEndReceipt{Ended: ended, OpenTasks: open})
				return
			}
			var input struct {
				Project string `json:"project"`
				Title   string `json:"title"`
			}
			if req.ContentLength != 0 {
				if err := json.NewDecoder(http.MaxBytesReader(writer, req.Body, 1<<16)).Decode(&input); err != nil {
					apierr.Write(writer, http.StatusBadRequest, err)
					return
				}
			}
			project, newProject, title := strings.TrimSpace(input.Project), "", strings.TrimSpace(input.Title)
			if action == "start" {
				proposed, create, name, found, err := offer(ctx, id)
				if err != nil {
					apierr.Write(writer, http.StatusServiceUnavailable, err)
					return
				}
				if !found {
					apierr.Write(writer, http.StatusNotFound, errors.New("no direction is offered for this conversation: make it one with …/make"))
					return
				}
				if project == "" {
					project, newProject = proposed, create
				}
				if title == "" {
					title = name
				}
			}
			leader, err := makeDirection(ctx, id, project, newProject, title)
			if errors.Is(err, settings.ErrProfileConflict) || errors.Is(err, ErrUnavailable) {
				writeError(writer, err)
			} else if err != nil {
				apierr.Write(writer, http.StatusConflict, err)
			} else {
				apierr.WriteJSON(writer, struct {
					Leader *Leader `json:"leader"`
				}{leader})
			}
		})
	}
}

// OpenTasks reads who follows up an ending direction's open tasks from the optional DirectionEndRequest body (#32807).
// No body and no choice are the main conversation, as before the choice existed, so older clients keep handing them back.
func OpenTasks(writer http.ResponseWriter, req *http.Request) (assistantwire.DirectionOpenTasks, error) {
	var in assistantwire.DirectionEndRequest
	if req.Body != nil && req.ContentLength != 0 {
		err := json.NewDecoder(http.MaxBytesReader(writer, req.Body, 1<<16)).Decode(&in)
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
	}
	switch in.OpenTasks {
	case "", assistantwire.DirectionOpenTasksMain:
		return assistantwire.DirectionOpenTasksMain, nil
	case assistantwire.DirectionOpenTasksKeep:
		return in.OpenTasks, nil
	}
	return "", fmt.Errorf("open_tasks must be %q or %q", assistantwire.DirectionOpenTasksKeep, assistantwire.DirectionOpenTasksMain)
}
