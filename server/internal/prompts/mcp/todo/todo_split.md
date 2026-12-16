Atomically split an open to-do. Children inherit direction_id/project and set split_from. Explicit splits only.{{template "shared/mcp_language" .}}

```json
{
  "type": "object",
  "required": ["id", "children"],
  "properties": {
    "id": {"type": "string"},
    "children": {
      "type": "array",
      "minItems": 1,
      "maxItems": 20,
      "items": {
        "type": "object",
        "required": ["title"],
        "properties": {
          "title": {"type": "string"},
          "notes": {"type": "string"},
          "priority": {"type": "string", "enum": ["high", "normal", "low"]},
          "after_indices": {"type": "array", "items": {"type": "integer", "minimum": 0}, "description": "0-based batch prereqs (no cycles)"},
          "after": {"type": "array", "items": {"type": "string"}, "description": "sibling prereq IDs"},
          "move_blocker_ids": {"type": "array", "items": {"type": "string"}},
          "copy_repo_links": {"type": "boolean"}
        },
        "additionalProperties": false
      }
    }
  },
  "additionalProperties": false
}
```
