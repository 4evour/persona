Give the user's spoken answer to the pending question card currently being asked (from this conversation or an agent on another computer). Put the user's answer in answer, as they said it. Approving a plan, allowing a tool, deleting, sending outward or deploying is never done by voice: ask the user to tap the card on their phone instead.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["answer"],
  "properties": {
    "answer": {"type": "string", "description": "The user's answer, in their words"}
  }
}
```
