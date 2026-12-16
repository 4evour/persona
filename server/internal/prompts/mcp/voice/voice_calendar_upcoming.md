List the user's upcoming meetings from their calendar (both video and in-person meetings), including time, location, organizer, attendees, and a brief note of what was said last time when a matching past recording exists. Use it when asked about the next meeting, today's schedule, who is attending, or what was discussed last time. Only reads.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Optional words to filter meetings by title, attendee or location"}
  }
}
```
