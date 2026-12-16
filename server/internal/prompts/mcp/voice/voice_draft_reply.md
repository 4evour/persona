Draft a reply to an open inbox item (by inbox_id from inbox_list) and send a confirmation card to the user's phone. Never sends the message itself: after calling this, read the draft and recipient aloud and tell the user to tap Confirm on their phone to send. Only call when the user explicitly asks to draft or reply to a message.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["inbox_id"],
  "properties": {
    "inbox_id": {"type": "string", "description": "The inbox item ID from inbox_list"},
    "instruction": {"type": "string", "description": "What the user wants the reply to say, in their words"},
    "text": {"type": "string", "description": "Optional exact reply wording if the user dictated it verbatim"}
  }
}
```
