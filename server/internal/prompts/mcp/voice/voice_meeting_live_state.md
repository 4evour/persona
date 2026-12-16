{{- /* The voice model's meeting_live_state quick read tool: inspects active meetings (topic, highlights, recent mentions of the owner) via hub recordings?now=1 and /recordings/{id}/live. */ -}}
Read the live state of ongoing meetings (current topic, highlights, and whether the owner or watched topics were recently mentioned). Use this when the user asks how a meeting is going or whether they were mentioned, and answer in two or three short spoken sentences.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "properties": {
    "recording_id": {
      "type": "string",
      "description": "Optional live recording ID; omit to read all ongoing meetings."
    }
  }
}
```
