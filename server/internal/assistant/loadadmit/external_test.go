package loadadmit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

var externalTestNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

func writeExternalJSON(t *testing.T, dir, name string, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func heavyDocument(sampleUnix int64, jobs ...any) map[string]any {
	return map[string]any{"sample_unix": sampleUnix, "jobs": jobs}
}

func TestHeavyJobsRampReservation(t *testing.T) {
	started := func(age time.Duration) int64 { return externalTestNow.Add(-age).Unix() }
	cases := []struct {
		name string
		job  map[string]any
		want int64
	}{
		{"at start reserves full peak", map[string]any{
			"started_unix": started(0), "peak_bytes": 8 * GiB}, 8 * GiB},
		{"half ramp reserves un-realized half", map[string]any{
			"started_unix": started(45 * time.Second), "peak_bytes": 8 * GiB, "ramp_seconds": 90}, 4 * GiB},
		{"default ramp is ninety seconds", map[string]any{
			"started_unix": started(45 * time.Second), "peak_memory_bytes": 8 * GiB}, 4 * GiB},
		{"rfc3339 start time", map[string]any{
			"started_at": externalTestNow.Add(-45 * time.Second).Format(time.RFC3339), "peak_bytes": 8 * GiB}, 4 * GiB},
		{"fully ramped adds nothing", map[string]any{
			"started_unix": started(91 * time.Second), "peak_bytes": 8 * GiB}, 0},
		{"realized memory subtracts directly", map[string]any{
			"started_unix": started(time.Hour), "peak_bytes": 8 * GiB, "current_memory_bytes": 2 * GiB}, 6 * GiB},
		{"realized at peak adds nothing", map[string]any{
			"started_unix": started(0), "peak_bytes": 8 * GiB, "realized_memory_bytes": 8 * GiB}, 0},
		{"finished job ignored", map[string]any{
			"started_unix": started(0), "state": "completed", "peak_bytes": 8 * GiB}, 0},
		{"done flag ignored", map[string]any{
			"started_unix": started(0), "done": true, "peak_bytes": 8 * GiB}, 0},
		{"missing start without realized reading ignored", map[string]any{
			"peak_bytes": 8 * GiB}, 0},
		{"missing peak ignored", map[string]any{
			"started_unix": started(0)}, 0},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeExternalJSON(t, dir, fmt.Sprintf("heavy-%d.json", i),
				heavyDocument(externalTestNow.Unix(), tc.job))
			got := ReadExternalSignals(assistantwire.ExternalSignalConfig{HeavyJobsPath: path}, externalTestNow)
			if got.HeavyStatus() != ExternalOK || got.HeavyReservedBytes() != tc.want {
				t.Fatalf("reading = status %q reserved %d, want ok/%d", got.HeavyStatus(), got.HeavyReservedBytes(), tc.want)
			}
		})
	}
}

func TestHeavyJobsAggregatesAndStaleFallsBackToZero(t *testing.T) {
	dir := t.TempDir()
	started := externalTestNow.Unix()
	path := writeExternalJSON(t, dir, "heavy.json", heavyDocument(externalTestNow.Unix(),
		map[string]any{"id": "a", "started_unix": started, "peak_bytes": 4 * GiB},
		map[string]any{"id": "b", "started_unix": started, "peak_bytes": 2 * GiB}))
	cfg := assistantwire.ExternalSignalConfig{HeavyJobsPath: path}
	if got := ReadExternalSignals(cfg, externalTestNow); got.HeavyReservedBytes() != 6*GiB {
		t.Fatalf("aggregate = %d, want 6GiB", got.HeavyReservedBytes())
	}

	stalePath := writeExternalJSON(t, dir, "heavy-stale.json", heavyDocument(externalTestNow.Add(-181*time.Second).Unix(),
		map[string]any{"started_unix": started, "peak_bytes": 4 * GiB}))
	cfg.HeavyJobsPath = stalePath
	got := ReadExternalSignals(cfg, externalTestNow)
	if got.HeavyStatus() != ExternalStale || got.HeavyReservedBytes() != 0 {
		t.Fatalf("stale = %q/%d, want stale/0", got.HeavyStatus(), got.HeavyReservedBytes())
	}
	cfg.HeavyJobsMaxAgeSeconds = 300
	if got := ReadExternalSignals(cfg, externalTestNow); got.HeavyStatus() != ExternalOK || got.HeavyReservedBytes() != 4*GiB {
		t.Fatalf("configured max age = %q/%d, want ok/4GiB", got.HeavyStatus(), got.HeavyReservedBytes())
	}
}

func TestExternalSignalMissingMalformedAndFutureFailOpen(t *testing.T) {
	dir := t.TempDir()
	cfg := assistantwire.ExternalSignalConfig{HeavyJobsPath: filepath.Join(dir, "absent.json")}
	got := ReadExternalSignals(cfg, externalTestNow)
	if got.HeavyStatus() != ExternalMissing || got.HeavyReservedBytes() != 0 {
		t.Fatalf("missing = %q/%d", got.HeavyStatus(), got.HeavyReservedBytes())
	}

	malformed := filepath.Join(dir, "malformed.json")
	if err := os.WriteFile(malformed, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.HeavyJobsPath = malformed
	if got := ReadExternalSignals(cfg, externalTestNow); got.HeavyStatus() != ExternalInvalid || got.HeavyReservedBytes() != 0 {
		t.Fatalf("malformed = %q/%d", got.HeavyStatus(), got.HeavyReservedBytes())
	}

	future := writeExternalJSON(t, dir, "future.json", heavyDocument(externalTestNow.Add(2*time.Minute).Unix()))
	cfg.HeavyJobsPath = future
	if got := ReadExternalSignals(cfg, externalTestNow); got.HeavyStatus() != ExternalInvalid {
		t.Fatalf("future sample = %q, want invalid", got.HeavyStatus())
	}

	if got := ReadExternalSignals(assistantwire.ExternalSignalConfig{}, externalTestNow); got.HeavyStatus() != ExternalDisabled || got.HostStatus() != ExternalDisabled {
		t.Fatalf("zero config = %q/%q, want disabled", got.HeavyStatus(), got.HostStatus())
	}
}

func TestHostMemoryFreezeAndRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host.json")
	cfg := assistantwire.ExternalSignalConfig{HostMemoryPath: path, HostMemoryMinAvailableBytes: 3 * GiB}
	writeHost := func(available int64, at time.Time) {
		t.Helper()
		writeExternalJSON(t, dir, "host.json", map[string]any{
			"sample_unix": at.Unix(), "available_bytes": available})
	}

	writeHost(2*GiB, externalTestNow)
	got := ReadExternalSignals(cfg, externalTestNow)
	if !got.HostBlocked() || got.HostStatus() != ExternalLow || got.HostAvailableBytes() != 2*GiB {
		t.Fatalf("low host = %+v, want blocked/low", got)
	}

	writeHost(4*GiB, externalTestNow)
	if got = ReadExternalSignals(cfg, externalTestNow); got.HostBlocked() || got.HostStatus() != ExternalOK {
		t.Fatalf("recovered host = %+v, want ok and unblocked", got)
	}

	writeHost(3*GiB, externalTestNow)
	if got = ReadExternalSignals(cfg, externalTestNow); got.HostBlocked() || got.HostStatus() != ExternalOK {
		t.Fatalf("threshold equality = %+v, want unblocked", got)
	}

	writeHost(1*GiB, externalTestNow.Add(-31*time.Second))
	if got = ReadExternalSignals(cfg, externalTestNow); got.HostBlocked() || got.HostStatus() != ExternalStale {
		t.Fatalf("stale host = %+v, want stale and unblocked", got)
	}

	cfg.HostMemoryMaxAgeSeconds = 60
	writeHost(4*GiB, externalTestNow.Add(-31*time.Second))
	if got = ReadExternalSignals(cfg, externalTestNow); got.HostBlocked() || got.HostStatus() != ExternalOK {
		t.Fatalf("fresh within configured max age = %+v, want ok", got)
	}
}

func TestHostMemoryMissingAndMalformedNeverBlock(t *testing.T) {
	dir := t.TempDir()
	cfg := assistantwire.ExternalSignalConfig{
		HostMemoryPath: filepath.Join(dir, "absent.json"), HostMemoryMinAvailableBytes: GiB}
	if got := ReadExternalSignals(cfg, externalTestNow); got.HostBlocked() || got.HostStatus() != ExternalMissing {
		t.Fatalf("missing host = %+v", got)
	}

	path := filepath.Join(dir, "host.json")
	if err := os.WriteFile(path, []byte(`{"sample_unix":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.HostMemoryPath = path
	if got := ReadExternalSignals(cfg, externalTestNow); got.HostBlocked() || got.HostStatus() != ExternalInvalid {
		t.Fatalf("missing available field = %+v", got)
	}

	cfg.HostMemoryMinAvailableBytes = 0
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"sample_unix":%d,"available_bytes":1}`, externalTestNow.Unix())), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadExternalSignals(cfg, externalTestNow); got.HostBlocked() || got.HostStatus() != ExternalInvalid {
		t.Fatalf("threshold absent = %+v", got)
	}
}

func TestExternalSignalFileModTimeIsFallbackTimestamp(t *testing.T) {
	dir := t.TempDir()
	path := writeExternalJSON(t, dir, "host.json", map[string]any{"available_bytes": GiB})
	cfg := assistantwire.ExternalSignalConfig{HostMemoryPath: path, HostMemoryMinAvailableBytes: 2 * GiB}
	old := externalTestNow.Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if got := ReadExternalSignals(cfg, externalTestNow); got.HostStatus() != ExternalStale || got.HostBlocked() {
		t.Fatalf("old mtime = %+v, want stale", got)
	}
	if err := os.Chtimes(path, externalTestNow, externalTestNow); err != nil {
		t.Fatal(err)
	}
	if got := ReadExternalSignals(cfg, externalTestNow); got.HostStatus() != ExternalLow || !got.HostBlocked() {
		t.Fatalf("fresh mtime = %+v, want low", got)
	}
}

func TestEvaluateAppliesHeavyReservationAndHostFreeze(t *testing.T) {
	in := baseInput(WorkloadStandard)
	in.available, in.totalMemory = 20*GiB, 20*GiB
	in.memoryFloor = 2 * GiB
	heavy := ExternalReading{heavyReserved: 8 * GiB, heavyStatus: ExternalOK}
	got := Evaluate(in.WithExternalReading(heavy))
	wantMemory := MemorySlots(20*GiB, 2*GiB, 8*GiB, MemoryStandardBytes)
	if got.MemorySlots() != wantMemory || got.Total() != wantMemory || got.ExternalReservedBytes() != 8*GiB {
		t.Fatalf("heavy result = %+v, want %d slots and 8GiB external reserve", got, wantMemory)
	}

	low := ExternalReading{hostStatus: ExternalLow, hostAvailable: 2 * GiB, hostThreshold: 3 * GiB}
	got = Evaluate(in.WithExternalReading(low))
	if got.Total() != 0 || !got.HostBlocked() || got.LimitedBy() != "host" {
		t.Fatalf("host freeze result = %+v, want zero host-limited slots", got)
	}
	stale := ExternalReading{heavyReserved: 8 * GiB, hostStatus: ExternalStale, hostAvailable: 0, hostThreshold: 3 * GiB}
	if got = Evaluate(in.WithExternalReading(stale)); got.Total() != wantMemory || got.HostBlocked() {
		t.Fatalf("stale host changed slots: %+v", got)
	}
}

func TestMemoryPolicyHostViolationAndHeavyReserve(t *testing.T) {
	low := ExternalReading{hostStatus: ExternalLow, hostAvailable: 2 * GiB, hostThreshold: 3 * GiB}
	policy := NewMemoryPolicy(2*GiB, WorkloadStandard, nil, 0, 0, low)
	if v := policy.reserveViolation(20 * GiB); v == nil || v.Key() != HostMemoryKey {
		t.Fatalf("host violation = %v, want %s", v, HostMemoryKey)
	}

	recovered := ExternalReading{hostStatus: ExternalOK, hostAvailable: 4 * GiB, hostThreshold: 3 * GiB}
	if v := NewMemoryPolicy(2*GiB, WorkloadStandard, nil, 0, 0, recovered).reserveViolation(20 * GiB); v != nil {
		t.Fatalf("recovered host violation = %v, want nil", v)
	}

	heavy := ExternalReading{heavyReserved: 8 * GiB, heavyStatus: ExternalOK}
	policy = NewMemoryPolicy(2*GiB, WorkloadStandard, nil, 0, 0, heavy)
	if v := policy.reserveViolation(12 * GiB); v == nil || v.Key() != MemoryReserveKey {
		t.Fatalf("heavy reserve violation = %v, want %s", v, MemoryReserveKey)
	}
}

func TestExternalSignalConcurrentReads(t *testing.T) {
	dir := t.TempDir()
	heavyPath := writeExternalJSON(t, dir, "heavy.json", heavyDocument(externalTestNow.Unix(),
		map[string]any{"started_unix": externalTestNow.Unix(), "peak_bytes": 4 * GiB}))
	hostPath := filepath.Join(dir, "host.json")
	writeHost := func(available int64) {
		data, err := json.Marshal(map[string]any{"sample_unix": externalTestNow.Unix(), "available_bytes": available})
		if err != nil {
			t.Error(err)
			return
		}
		tmp, err := os.CreateTemp(dir, "host-*.tmp")
		if err != nil {
			t.Error(err)
			return
		}
		name := tmp.Name()
		if _, err := tmp.Write(data); err != nil {
			tmp.Close()
			os.Remove(name)
			t.Error(err)
			return
		}
		tmp.Close()
		if err := os.Rename(name, hostPath); err != nil {
			os.Remove(name)
			t.Error(err)
		}
	}
	writeHost(2 * GiB)
	cfg := assistantwire.ExternalSignalConfig{
		HeavyJobsPath: heavyPath, HostMemoryPath: hostPath, HostMemoryMinAvailableBytes: 3 * GiB}

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				reading := ReadExternalSignals(cfg, externalTestNow)
				if reading.HeavyStatus() != ExternalOK || reading.HeavyReservedBytes() != 4*GiB {
					errs <- fmt.Errorf("heavy reading = %q/%d", reading.HeavyStatus(), reading.HeavyReservedBytes())
					return
				}
				in := baseInput(WorkloadStandard).WithExternalReading(reading)
				_ = Evaluate(in).Total()
				_ = NewMemoryPolicy(2*GiB, WorkloadStandard, nil, 0, 0, reading).reserveViolation(20 * GiB)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			writeHost(map[int]int64{0: 1 * GiB, 1: 8 * GiB}[i%2])
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
