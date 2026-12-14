package mcptoolgolden

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// CheckSchemas checks each tool's input schema on a list as the hub sends it, including the connector tools added to
// the embedded prompts (moved from internal/hub's tests with the lists' goldens): every enum is a non-empty array
// without an empty string (walkEnums), and every property or array item has an explicit type (walkTypes).
func CheckSchemas(t testing.TB, tools []proto.Tool) {
	t.Helper()
	for _, tl := range tools {
		if len(tl.InputSchema) == 0 {
			continue
		}
		var schema any
		if err := json.Unmarshal(tl.InputSchema, &schema); err != nil {
			t.Fatalf("%s: invalid input_schema: %v", tl.Name, err)
		}
		walkEnums(t, schema, tl.Name)
		walkTypes(t, schema, tl.Name, false)
	}
}

// walkEnums checks that every enum under node is a non-empty array without an empty string.
func walkEnums(t testing.TB, node any, path string) {
	obj, ok := node.(map[string]any)
	if !ok {
		return
	}
	if raw, has := obj["enum"]; has {
		vals, ok := raw.([]any)
		if !ok || len(vals) == 0 {
			t.Errorf("%s.enum must be a non-empty array, got %#v", path, raw)
		}
		for _, v := range vals {
			if s, ok := v.(string); ok && s == "" {
				t.Errorf(`%s.enum contains an empty string ""`, path)
			}
		}
	}
	for k, v := range obj {
		switch k {
		case "enum":
			continue
		case "properties", "$defs", "definitions", "patternProperties":
			if m, ok := v.(map[string]any); ok {
				for ck, cv := range m {
					walkEnums(t, cv, path+"."+k+"."+ck)
				}
			}
		default:
			switch x := v.(type) {
			case map[string]any:
				walkEnums(t, x, path+"."+k)
			case []any:
				for _, item := range x {
					walkEnums(t, item, path+"."+k+"[]")
				}
			}
		}
	}
}

// walkTypes checks that a property or array item has an explicit type; nested schemas with properties, items, enum or
// const need one too. A reference is the explicit exception: its target is checked in $defs.
func walkTypes(t testing.TB, node any, path string, requireType bool) {
	obj, ok := node.(map[string]any)
	if !ok {
		return
	}
	_, hasType := obj["type"]
	_, hasProperties := obj["properties"]
	_, hasItems := obj["items"]
	_, hasEnum := obj["enum"]
	_, hasConst := obj["const"]
	_, hasRef := obj["$ref"]
	if !hasType && (requireType || hasProperties || hasItems || hasEnum || hasConst) &&
		(!hasRef || hasProperties || hasItems || hasEnum || hasConst) {
		t.Errorf("%s: type is not defined", path)
	}
	for k, v := range obj {
		switch k {
		case "enum", "const":
			continue
		case "properties", "$defs", "definitions", "patternProperties", "dependentSchemas":
			if children, ok := v.(map[string]any); ok {
				for ck, cv := range children {
					walkTypes(t, cv, path+"."+k+"."+ck, k == "properties")
				}
			}
		case "items":
			switch items := v.(type) {
			case []any:
				for i, item := range items {
					walkTypes(t, item, fmt.Sprintf("%s.items[%d]", path, i), true)
				}
			default:
				walkTypes(t, items, path+".items", true)
			}
		default:
			switch x := v.(type) {
			case map[string]any:
				walkTypes(t, x, path+"."+k, false)
			case []any:
				for i, item := range x {
					walkTypes(t, item, fmt.Sprintf("%s.%s[%d]", path, k, i), false)
				}
			}
		}
	}
}
