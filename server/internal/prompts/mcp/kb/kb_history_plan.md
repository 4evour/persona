Show or edit what a source's history import reads (same selection rules as daily ingestion). Without `set`/`back_days`, refreshes and lists chats grouped by whole chat, user's messages + mentions only, or skipped (largest first with IDs and overrides). `set` updates per-chat overrides atomically (for daily ingestion too; match by ID or exact unique name). Widening scope clears prior approval so `kb_history_resume` is required again; narrowing keeps it. Never starts import: show the list, apply exceptions, then call `kb_history_resume` only after user confirmation. Requires `kb.history.enabled`.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "properties": {
    "source": {
      "type": "string",
      "description": "connector id from kb.history.sources; omitted: every configured source (required with set or back_days)"
    },
    "set": {
      "type": "array",
      "description": "per-chat settings to change, all or none",
      "items": {
        "type": "object",
        "required": ["chat"],
        "properties": {
          "chat": {
            "type": "string",
            "description": "the chat's id, or its exact name"
          },
          "read": {
            "type": "boolean",
            "description": "false: never read it (required unless reset)"
          },
          "store": {
            "type": "boolean",
            "description": "true: keep the whole chat; false: only the user's messages and mentions"
          },
          "days": {
            "type": ["integer", "null"],
            "description": "with store: how many days its lines are kept (null: as the rules say)"
          },
          "reset": {
            "type": "boolean",
            "description": "remove the chat's setting: the rules decide again"
          }
        }
      }
    },
    "back_days": {
      "type": ["integer", "null"],
      "description": "how many days back the import goes for this source; null: as far as the rules keep messages"
    }
  }
}
```
