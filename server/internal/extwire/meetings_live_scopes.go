package extwire

// Provider-neutral live meeting read routes open to extension tokens under kb.read.
// POST /api/v1/meetings/live/{id}/relay is not opened by any ambient scope: extmgr.Manager.authorize
// admits an extension token only while that extension has an actively running approved mcp_tools.do
// execution, and the handler verifies the exact request_id and approved text digest.
func init() {
	addRouteScopes(map[string]string{
		"GET /api/v1/meetings/live":              ScopeKBRead,
		"GET /api/v1/meetings/live/{id}/context": ScopeKBRead,
	})
}
