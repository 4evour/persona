List the user's open inbox items and recent @-mentions (Feishu/Lark, mail, and other sources) with urgency, sender, where it came from, and a short summary. Use it when asked who @-mentioned them, whether anything urgent came in, or what messages are waiting. Returns item IDs that draft_reply can use. Only reads.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "properties": {
    "filter": {
      "type": "string",
      "enum": ["needs_you", "mentions", "urgent", "all"],
      "description": "Filter open items: needs_you (default, urgent/@-mentions/action items), mentions (open items that @-mentioned the user, excluding @all-only announcements), urgent (urgent only), or all"
    },
    "query": {"type": "string", "description": "Optional keywords matching sender, chat/group, subject or summary"},
    "source": {"type": "string", "description": "Optional source filter such as lark or mail"}
  }
}
```
