package hub

import "github.com/nwverse/persona/server/internal/assistantwire"

// conversationOrganizeFeatures is Organize chats' hello feature (#32854): present only while the default manager
// serves its routes, so a client never offers it against an older manager.
func (h *Hub) conversationOrganizeFeatures() []string {
	if !h.defaultManagerNames(assistantwire.CapabilityConversationOrganize) {
		return nil
	}
	return []string{assistantwire.CapabilityConversationOrganize}
}
