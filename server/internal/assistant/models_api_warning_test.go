//go:build !assistant_shard || assistant_models

package assistant

import (
	"context"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
)

func TestClaudeAPIWarningSettingsApprovalAndReceipt(t *testing.T) {
	s, _, _ := modelService(t)
	putModelGroupProviders(t, s, "https://api.anthropic.com")
	setModel(t, s, "kb", ModelBinding{Provider: "launcher.old-provider"})
	p, err := s.prepareModelGroupProviderLocked(context.Background(), "kb", "launcher.new-provider")
	if err != nil {
		t.Fatal(err)
	}
	card := p.card(i18n.En)
	if !strings.Contains(card, "account") || !strings.Contains(card, "OAuth") {
		t.Fatal(card)
	}
	readback, err := s.applyModelGroupProvider(context.Background(), "kb", "launcher.new-provider", p.purpose.Revision, i18n.En, card)
	if err != nil || !strings.Contains(readback, `"api_warning"`) || !strings.Contains(readback, "OAuth") {
		t.Fatalf("%s %v", readback, err)
	}
}

func TestCacheKeepaliveExplicitChoices(t *testing.T) {
	if cacheKeepaliveOf(Settings{}).Enabled {
		t.Fatal("untouched settings must be off")
	}
	for _, value := range []bool{false, true} {
		if got := cacheKeepaliveOf(Settings{CacheKeepalive: &value}); got.Enabled != value {
			t.Fatalf("explicit %v lost", value)
		}
	}
}
