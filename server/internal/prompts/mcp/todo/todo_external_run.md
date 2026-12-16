Track a to-do in an external runner. running/waiting=working; done=review; failed/cancelled=follow-up. Updates idempotent; fresh run_id after terminal; unlink keeps to-do.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["id", "action"],
  "properties": {
    "id": {"type": "string"},
    "action": {"type": "string", "enum": ["link", "update", "unlink"]},
    "source": {"type": "string", "description": "slug (link/update)"},
    "run_id": {"type": "string", "description": "runner ID (link/update)"},
    "status": {"type": "string", "enum": ["running", "waiting", "done", "failed", "cancelled"]},
    "summary": {"type": "string"},
    "url": {"type": "string"},
    "updated_at": {"type": "string", "description": "RFC 3339 (link/update)"}
  },
  "additionalProperties": false
}
```
