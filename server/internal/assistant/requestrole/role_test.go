package requestrole

import (
	"net/http/httptest"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestExtensionRole(t *testing.T) {
	for _, tc := range []struct {
		role    string
		wantExt bool
		wantFul bool
	}{
		{"", false, true},
		{"full", false, true},
		{"extension", true, false},
		{"answer", false, false},
		{"scoped", false, false},
		{"read", false, false},
	} {
		req := httptest.NewRequest("GET", "/api/v1/assistant/followups", nil)
		if tc.role != "" {
			req.Header.Set(assistantwire.RoleHeader, tc.role)
		}
		if got := Extension(req); got != tc.wantExt {
			t.Errorf("role=%q Extension=%v want %v", tc.role, got, tc.wantExt)
		}
		if got := Full(req); got != tc.wantFul {
			t.Errorf("role=%q Full=%v want %v", tc.role, got, tc.wantFul)
		}
	}
}
