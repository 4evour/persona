List what Persona has scheduled for the user: upcoming follow-ups and reminders, soonest first, with when each runs. Use it when the user asks what Persona will remind them of. It is not the user's calendar: {{if .CalendarTool}}for calendar meetings, use calendar_upcoming{{else}}for meetings and events in the calendar, ask Persona{{end}}. Only reads.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "properties": {}
}
```
