package extwire

import "testing"

func TestAssistantVoiceReadRoutesStayReadOnly(t *testing.T) {
	t.Parallel()
	for _, route := range []string{
		"GET /api/v1/assistant/calls/{id}",
		"GET /api/v1/assistant/followups",
	} {
		if got := RouteScopes[route]; got != ScopeAssistantAsk {
			t.Errorf("RouteScopes[%q] = %q, want %q", route, got, ScopeAssistantAsk)
		}
	}
	for _, closed := range []string{
		"GET /api/v1/assistant/calls",
		"POST /api/v1/assistant/calls/{id}/state",
		"POST /api/v1/assistant/calls/{id}/feedback",
		"POST /api/v1/assistant/followups/{id}/run",
		"DELETE /api/v1/assistant/followups/{id}",
	} {
		if got, ok := RouteScopes[closed]; ok {
			t.Errorf("%q is opened by %q: must stay full-credentials only", closed, got)
		}
	}
}
