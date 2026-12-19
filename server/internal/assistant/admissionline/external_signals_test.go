package admissionline

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestExternalSignalsResolveOnlyForTheirMachine(t *testing.T) {
	dir := t.TempDir()
	heavyPath := filepath.Join(dir, "heavy.json")
	hostPath := filepath.Join(dir, "host.json")
	cfg := assistantwire.AdmissionSettings{ExternalSignals: map[string]assistantwire.ExternalSignalConfig{
		"machine-a": {
			HeavyJobsPath: heavyPath, HeavyJobsRampSeconds: 45,
			HostMemoryPath: hostPath, HostMemoryMinAvailableBytes: 3 << 30,
		},
	}}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	eff := EffectiveLimits(cfg, "machine-a", "linux", false, "", now, time.UTC)
	got := eff.Limits().ExternalSignals()
	if got.HeavyJobsPath != heavyPath || got.HeavyJobsRampSeconds != 45 ||
		got.HostMemoryPath != hostPath || got.HostMemoryMinAvailableBytes != 3<<30 {
		t.Fatalf("resolved signals = %+v", got)
	}
	other := EffectiveLimits(cfg, "machine-b", "linux", false, "", now, time.UTC).Limits().ExternalSignals()
	if other.HeavyJobsPath != "" || other.HostMemoryPath != "" || other.HostMemoryMinAvailableBytes != 0 {
		t.Fatalf("signals leaked to another machine: %+v", other)
	}
}

func TestValidateExternalSignals(t *testing.T) {
	dir := t.TempDir()
	heavy := filepath.Join(dir, "heavy.json")
	host := filepath.Join(dir, "host.json")
	valid := assistantwire.ExternalSignalConfig{
		HeavyJobsPath: heavy, HeavyJobsMaxAgeSeconds: 60, HeavyJobsRampSeconds: 90,
		HostMemoryPath: host, HostMemoryMinAvailableBytes: 3 << 30, HostMemoryMaxAgeSeconds: 15,
	}
	if err := ValidateSettings(assistantwire.AdmissionSettings{
		ExternalSignals: map[string]assistantwire.ExternalSignalConfig{"machine-a": valid},
	}); err != nil {
		t.Fatalf("valid signals rejected: %v", err)
	}

	cases := []struct {
		name string
		edit func(*assistantwire.ExternalSignalConfig)
	}{
		{"relative heavy path", func(c *assistantwire.ExternalSignalConfig) { c.HeavyJobsPath = "relative.json" }},
		{"heavy path with parent segment", func(c *assistantwire.ExternalSignalConfig) { c.HeavyJobsPath = dir + "/../heavy.json" }},
		{"negative heavy max age", func(c *assistantwire.ExternalSignalConfig) { c.HeavyJobsMaxAgeSeconds = -1 }},
		{"excessive heavy ramp", func(c *assistantwire.ExternalSignalConfig) { c.HeavyJobsRampSeconds = 86401 }},
		{"relative host path", func(c *assistantwire.ExternalSignalConfig) { c.HostMemoryPath = "host.json" }},
		{"negative host max age", func(c *assistantwire.ExternalSignalConfig) { c.HostMemoryMaxAgeSeconds = -5 }},
		{"host path without threshold", func(c *assistantwire.ExternalSignalConfig) { c.HostMemoryMinAvailableBytes = 0 }},
		{"threshold without host path", func(c *assistantwire.ExternalSignalConfig) {
			c.HostMemoryPath = ""
			c.HostMemoryMinAvailableBytes = 3 << 30
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			tc.edit(&cfg)
			err := ValidateSettings(assistantwire.AdmissionSettings{
				ExternalSignals: map[string]assistantwire.ExternalSignalConfig{"machine-a": cfg},
			})
			if err == nil {
				t.Fatal("invalid signal setting accepted")
			}
		})
	}

	if err := ValidateSettings(assistantwire.AdmissionSettings{
		ExternalSignals: map[string]assistantwire.ExternalSignalConfig{"": valid},
	}); err == nil {
		t.Fatal("empty machine key accepted")
	}
	if !ResourceRefusal("assistant-tasks.admission_host_memory") {
		t.Fatal("host-memory refusal must be re-evaluated as a resource line")
	}
}
