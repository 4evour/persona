List the user's open to-dos (title, state, due time) and pending cards waiting for the user across computers (questions, plans, permissions). Use it when the user asks what is on their list, what is due, or what is still waiting for them today, then answer in your own words. Only reads; to add, change or finish a to-do, hand it over with delegate_task.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Optional words a to-do's title should contain; omit for all open to-dos"}
  }
}
```
