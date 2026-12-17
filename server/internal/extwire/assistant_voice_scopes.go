package extwire

// Read-only assistant routes used by the voice extension (voice_schedule_list and outbound mode "call" verification)
// follow the same assistant.ask scope as GET /api/v1/assistant and conversation feeds. Listing all calls and all
// mutating routes (GET /api/v1/assistant/calls, POST .../state, POST .../feedback, POST .../followups/{id}/run,
// DELETE .../followups/{id}) stay full-credentials only.
func init() {
	addRouteScopes(map[string]string{
		"GET /api/v1/assistant/calls/{id}": ScopeAssistantAsk,
		"GET /api/v1/assistant/followups":  ScopeAssistantAsk,
	})
}
