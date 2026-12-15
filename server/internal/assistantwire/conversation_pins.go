package assistantwire

import "github.com/nwverse/persona/server/internal/wireids"

const (
	RoutePinConversation    = "POST /api/v1/assistant/conversations/{id}/pin"
	RouteUnpinConversation  = "DELETE /api/v1/assistant/conversations/{id}/pin"
	RouteEndAndPinDirection = "POST /api/v1/assistant/directions/{id}/end-and-pin"
	ConversationPinsHeader  = "X-Persona-Conversation-Pins"
)

func init() {
	Routes = append(Routes, RoutePinConversation, RouteUnpinConversation, RouteEndAndPinDirection)
}

// ConversationPinCapabilities are read-only profile fields. The two pin fields rely on the same
// hub-attested routes. The manager supplies their semantics. DirectionEndOpenTasks says the manager reads
// DirectionEndRequest; a client shows the choice only then (#32807).
type ConversationPinCapabilities struct {
	ConversationPinsSupported  bool `json:"conversation_pins_supported"`
	ConversationPinsOrthogonal bool `json:"conversation_pins_orthogonal"`
	DirectionEndOpenTasks      bool `json:"direction_end_open_tasks"`
}

// DirectionOpenTasks says who follows up an ending direction's open tasks (#32807).
type DirectionOpenTasks string

const (
	// DirectionOpenTasksMain hands them to the main conversation. A request without a choice gets it.
	DirectionOpenTasksMain DirectionOpenTasks = "main"
	// DirectionOpenTasksKeep leaves them with the conversation, which follows them up as an ordinary chat.
	DirectionOpenTasksKeep DirectionOpenTasks = "keep"
)

// DirectionEndRequest is the optional body of POST …/directions/{id}/end and …/end-and-pin.
type DirectionEndRequest struct {
	OpenTasks DirectionOpenTasks `json:"open_tasks,omitempty"`
}

// DirectionEndReceipt answers POST …/directions/{id}/end: ended is false for a conversation that is no direction.
type DirectionEndReceipt struct {
	Ended     bool               `json:"ended"`
	OpenTasks DirectionOpenTasks `json:"open_tasks"`
}

type ConversationPin struct {
	ConversationID wireids.ConversationID `json:"conversation_id"`
	MachineID      wireids.MachineID      `json:"machine_id"`
}

type ConversationPinReceipt struct {
	ConversationID wireids.ConversationID `json:"conversation_id"`
	Pinned         bool                   `json:"pinned"`
	Changed        bool                   `json:"changed"`
}

type EndAndPinReceipt struct {
	ConversationPinReceipt
	Ended     bool               `json:"ended"`
	OpenTasks DirectionOpenTasks `json:"open_tasks"`
}
