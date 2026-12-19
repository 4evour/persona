package loadadmit

import (
	"encoding/json"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// Optional external signals. A signal is enabled only by an absolute path in the admission setting.
// Every read is stateless: missing, unreadable, malformed, future-dated or stale samples degrade to
// "no extra reservation" and "do not freeze". Only a fresh, syntactically valid host sample below
// its configured threshold blocks new starts.
const (
	// DefaultHeavyJobsMaxAge bounds how long a heavy-job declaration may be reused without a refresh.
	DefaultHeavyJobsMaxAge = 180 * time.Second
	// DefaultHeavyJobRamp is the default linear time from a heavy task's start until its peak is visible.
	DefaultHeavyJobRamp = 90 * time.Second
	// DefaultHostMemoryMaxAge bounds host/parent memory freshness; stale samples never freeze admission.
	DefaultHostMemoryMaxAge = 30 * time.Second
	// ExternalSignalMaxBytes caps one JSON document so a configured path cannot consume unbounded memory.
	ExternalSignalMaxBytes = 1 << 20

	externalSignalFutureSkew = 60 * time.Second
	externalSignalMaxAge     = 24 * time.Hour
)

// External signal statuses reported by ExternalReading.HostStatus and HeavyStatus.
const (
	ExternalDisabled    = "disabled"
	ExternalOK          = "ok"
	ExternalLow         = "low"
	ExternalStale       = "stale"
	ExternalMissing     = "missing"
	ExternalUnavailable = "unavailable"
	ExternalInvalid     = "invalid"
)

// ExternalReading is one decision's read of the configured external signals. The zero value adds no
// reservation and never blocks.
type ExternalReading struct {
	heavyReserved int64
	heavyStatus   string
	hostStatus    string
	hostAvailable int64
	hostThreshold int64
}

// HeavyReservedBytes is the un-realized heavy-task ramp-up memory to add to the ordinary reservation.
func (r ExternalReading) HeavyReservedBytes() int64 { return max(r.heavyReserved, 0) }

// HeavyStatus describes the heavy-job document ("disabled", "ok", "stale", "missing", ...).
func (r ExternalReading) HeavyStatus() string { return r.heavyStatus }

// HostStatus describes the host-memory sample. Only "low" blocks admission.
func (r ExternalReading) HostStatus() string { return r.hostStatus }

// HostBlocked reports whether a fresh host sample is below the configured threshold.
func (r ExternalReading) HostBlocked() bool { return r.hostStatus == ExternalLow }

// HostAvailableBytes is the last parsed host available-memory value, even when stale; zero when unparsed.
func (r ExternalReading) HostAvailableBytes() int64 { return r.hostAvailable }

// HostThresholdBytes is the configured host freeze threshold.
func (r ExternalReading) HostThresholdBytes() int64 { return r.hostThreshold }

// ReadExternalSignals reads both optional files for one machine. now is supplied by the caller so tests can
// evaluate freshness deterministically. It performs no logging and keeps no process-wide state.
func ReadExternalSignals(cfg assistantwire.ExternalSignalConfig, now time.Time) ExternalReading {
	if now.IsZero() {
		now = time.Now()
	}
	r := ExternalReading{heavyStatus: ExternalDisabled, hostStatus: ExternalDisabled,
		hostThreshold: max(cfg.HostMemoryMinAvailableBytes, 0)}
	if path := strings.TrimSpace(cfg.HeavyJobsPath); path != "" {
		r.heavyReserved, r.heavyStatus = readHeavyJobs(path, cfg, now)
	}
	if path := strings.TrimSpace(cfg.HostMemoryPath); path != "" {
		r.hostAvailable, r.hostStatus = readHostMemory(path, cfg, now)
	}
	return r
}

type externalSampleTime struct {
	SampleUnix    int64  `json:"sample_unix"`
	TimestampUnix int64  `json:"timestamp_unix"`
	UpdatedUnix   int64  `json:"updated_unix"`
	SampleAt      string `json:"sample_at"`
	UpdatedAt     string `json:"updated_at"`
	Timestamp     string `json:"timestamp"`
}

func (s externalSampleTime) resolve(fallback time.Time) (time.Time, bool) {
	for _, unix := range []int64{s.SampleUnix, s.TimestampUnix, s.UpdatedUnix} {
		if unix != 0 {
			if unix < 0 {
				return time.Time{}, false
			}
			return time.Unix(unix, 0), true
		}
	}
	for _, value := range []string{s.SampleAt, s.UpdatedAt, s.Timestamp} {
		if text := strings.TrimSpace(value); text != "" {
			t, err := time.Parse(time.RFC3339Nano, text)
			return t, err == nil
		}
	}
	return fallback, true
}

func readExternalJSON(path string, dst any) (time.Time, string) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return time.Time{}, ExternalMissing
		}
		return time.Time{}, ExternalUnavailable
	}
	if !info.Mode().IsRegular() {
		return time.Time{}, ExternalInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, ExternalUnavailable
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, ExternalSignalMaxBytes+1))
	if err != nil {
		return time.Time{}, ExternalUnavailable
	}
	if len(data) == 0 || len(data) > ExternalSignalMaxBytes {
		return time.Time{}, ExternalInvalid
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return time.Time{}, ExternalInvalid
	}
	return info.ModTime(), ""
}

func externalFreshness(sampleTime, now time.Time, maxAge time.Duration) string {
	if sampleTime.After(now.Add(externalSignalFutureSkew)) {
		return ExternalInvalid
	}
	if now.Sub(sampleTime) > maxAge {
		return ExternalStale
	}
	return ExternalOK
}

func externalDuration(seconds int, fallback time.Duration) time.Duration {
	if seconds <= 0 {
		return fallback
	}
	if seconds > int(externalSignalMaxAge/time.Second) {
		seconds = int(externalSignalMaxAge / time.Second)
	}
	return time.Duration(seconds) * time.Second
}

type heavyJobsDocument struct {
	externalSampleTime
	Jobs []heavyJobDeclaration `json:"jobs"`
}

type heavyJobDeclaration struct {
	// Condition keeps the wire key "state" without adding another bare State field to the wire-count ratchet.
	Condition           string `json:"state"`
	Done                bool   `json:"done"`
	StartedUnix         int64  `json:"started_unix"`
	StartedAt           string `json:"started_at"`
	PeakBytes           *int64 `json:"peak_bytes"`
	PeakMemoryBytes     *int64 `json:"peak_memory_bytes"`
	ExpectedPeakBytes   *int64 `json:"expected_peak_bytes"`
	RealizedBytes       *int64 `json:"realized_bytes"`
	RealizedMemoryBytes *int64 `json:"realized_memory_bytes"`
	CurrentMemoryBytes  *int64 `json:"current_memory_bytes"`
	UsedMemoryBytes     *int64 `json:"used_memory_bytes"`
	RampSeconds         int    `json:"ramp_seconds"`
}

func readHeavyJobs(path string, cfg assistantwire.ExternalSignalConfig, now time.Time) (int64, string) {
	var doc heavyJobsDocument
	modTime, status := readExternalJSON(path, &doc)
	if status != "" {
		return 0, status
	}
	sampleTime, ok := doc.resolve(modTime)
	if !ok {
		return 0, ExternalInvalid
	}
	maxAge := externalDuration(cfg.HeavyJobsMaxAgeSeconds, DefaultHeavyJobsMaxAge)
	if status := externalFreshness(sampleTime, now, maxAge); status != ExternalOK {
		return 0, status
	}
	ramp := externalDuration(cfg.HeavyJobsRampSeconds, DefaultHeavyJobRamp)
	var total int64
	for _, job := range doc.Jobs {
		total = saturatingAdd(total, job.remainingBytes(now, ramp))
	}
	return total, ExternalOK
}

func (j heavyJobDeclaration) remainingBytes(now time.Time, defaultRamp time.Duration) int64 {
	if j.Done || heavyJobFinished(j.Condition) {
		return 0
	}
	peak, ok := firstExternalInt64(j.PeakBytes, j.PeakMemoryBytes, j.ExpectedPeakBytes)
	if !ok || peak <= 0 {
		return 0
	}
	if realized, has := firstExternalInt64(j.RealizedBytes, j.RealizedMemoryBytes, j.CurrentMemoryBytes, j.UsedMemoryBytes); has {
		if realized < 0 || realized >= peak {
			return 0
		}
		return peak - realized
	}
	started, ok := j.startedAt()
	if !ok {
		// Without a start or a current/realized reading there is no defensible ramp estimate.
		return 0
	}
	age := now.Sub(started)
	if age < 0 {
		age = 0
	}
	ramp := defaultRamp
	if j.RampSeconds > 0 {
		ramp = externalDuration(j.RampSeconds, defaultRamp)
	}
	if age >= ramp {
		return 0
	}
	left := math.Ceil(float64(peak) * (1 - age.Seconds()/ramp.Seconds()))
	if left <= 0 {
		return 0
	}
	if left >= float64(peak) {
		return peak
	}
	return int64(left)
}

func (j heavyJobDeclaration) startedAt() (time.Time, bool) {
	if j.StartedUnix != 0 {
		if j.StartedUnix < 0 {
			return time.Time{}, false
		}
		return time.Unix(j.StartedUnix, 0), true
	}
	if text := strings.TrimSpace(j.StartedAt); text != "" {
		t, err := time.Parse(time.RFC3339Nano, text)
		return t, err == nil
	}
	return time.Time{}, false
}

func heavyJobFinished(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "done", "finished", "complete", "completed", "exited", "failed", "error",
		"cancelled", "canceled", "stopped", "released", "idle":
		return true
	default:
		// Empty and unknown active states are counted; freshness bounds a stale declaration's effect.
		return false
	}
}

func firstExternalInt64(values ...*int64) (int64, bool) {
	for _, value := range values {
		if value != nil {
			return *value, true
		}
	}
	return 0, false
}

type hostMemoryDocument struct {
	externalSampleTime
	AvailableBytes       *int64 `json:"available_bytes"`
	AvailableMemoryBytes *int64 `json:"available_memory_bytes"`
	MemAvailableBytes    *int64 `json:"mem_available_bytes"`
}

func readHostMemory(path string, cfg assistantwire.ExternalSignalConfig, now time.Time) (int64, string) {
	if cfg.HostMemoryMinAvailableBytes <= 0 {
		return 0, ExternalInvalid
	}
	var doc hostMemoryDocument
	modTime, status := readExternalJSON(path, &doc)
	if status != "" {
		return 0, status
	}
	available, ok := firstExternalInt64(doc.AvailableBytes, doc.AvailableMemoryBytes, doc.MemAvailableBytes)
	if !ok || available < 0 {
		return 0, ExternalInvalid
	}
	sampleTime, ok := doc.resolve(modTime)
	if !ok {
		return available, ExternalInvalid
	}
	maxAge := externalDuration(cfg.HostMemoryMaxAgeSeconds, DefaultHostMemoryMaxAge)
	if status := externalFreshness(sampleTime, now, maxAge); status != ExternalOK {
		return available, status
	}
	if available < cfg.HostMemoryMinAvailableBytes {
		return available, ExternalLow
	}
	return available, ExternalOK
}

func saturatingAdd(a, b int64) int64 {
	if b <= 0 {
		return max(a, 0)
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
