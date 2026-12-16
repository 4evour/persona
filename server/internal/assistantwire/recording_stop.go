package assistantwire

// recordingStopRoutes: the owner's Stop of a meeting through the hub, from any device (#22551,
// docs/assistant/meeting-minutes.md "Stopping a meeting from anywhere"), and Keep Recording after a reminder while it
// records (#22603, "Reminders while a meeting records"); served by the recording module, full credentials only (not in
// extwire.RouteScopes).
var recordingStopRoutes = []string{
	"POST /api/v1/recordings/{id}/stop",
	"POST /api/v1/recordings/{id}/keep",
	"PUT /api/v1/recordings/{id}/attendance",
	"GET /api/v1/recordings/watch-list",
	"PUT /api/v1/recordings/watch-list",
	"GET /api/v1/recordings/{id}/mentions",
	"POST /api/v1/recordings/{id}/mentions/{mention_id}/action",
	"POST /api/v1/recordings/{id}/relay",
}

func init() { Routes = append(Routes, recordingStopRoutes...) }

// MeetingReminderKeyPrefix starts the related key of a reminder's push while a meeting records (#22603),
// "meeting-reminder:<recording id>:<reason>"; the hub names MeetingReminderCategory as that push's category (#22604),
// whose one button on the iPhone ends the meeting (apple/Persona/Recording/MeetingHubStop.swift).
// MeetingMentionKeyPrefix starts the related key of a live meeting mention alert push,
// "meeting-mention:<recording id>:<mention id>"; the hub names MeetingMentionCategory as that push's category.
const (
	MeetingReminderKeyPrefix = "meeting-reminder:"
	MeetingReminderCategory  = "MEETING_GUARD"
	MeetingMentionKeyPrefix  = "meeting-mention:"
	MeetingMentionCategory   = "MEETING_MENTION"
)
