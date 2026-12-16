Relay owner text in a live meeting (<=10s, else chat). Needs phone confirmation; set recording_id if multiple.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["text"],
  "properties": {
    "recording_id": {
      "type": "string"
    },
    "text": {
      "type": "string"
    }
  }
}
```
