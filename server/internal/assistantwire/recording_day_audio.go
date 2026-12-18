package assistantwire

// recordingDayAudioRoutes: background all-day recording upload setting and upload-complete marker
// (#34946, #34994); served by the recording module, full credentials only (not in extwire.RouteScopes).
var recordingDayAudioRoutes = []string{
	"POST /api/v1/recordings/{id}/audio/complete",
	"PUT /api/v1/recordings/day-audio-upload",
}

func init() { Routes = append(Routes, recordingDayAudioRoutes...) }
