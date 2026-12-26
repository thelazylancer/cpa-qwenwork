package qwenwork

import (
	"strings"
)

// sanitizeToolSchemas removes or inlines JSON Schema "$ref" entries that certain QwenWork
// upstreams reject with 400 "illegal $ref" errors, and pads empty content on Kimi tool-call turns.
func sanitizeToolSchemas(body map[string]any, model string) {
	if tools, ok := body["tools"].([]any); ok {
		for _, item := range tools {
			tm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if fn, ok := tm["function"].(map[string]any); ok {
				if params, ok := fn["parameters"].(map[string]any); ok {
					defs := extractSchemaDefs(params)
					stripAndInlineRefs(params, defs, 0)
					delete(params, "$defs")
					delete(params, "definitions")
				}
			}
		}
	}

	if strings.Contains(strings.ToLower(model), "kimi") {
		padKimiToolCallContent(body)
	}
}

func extractSchemaDefs(root map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, key := range []string{"$defs", "definitions"} {
		if m, ok := root[key].(map[string]any); ok {
			for name, raw := range m {
				if sub, ok := raw.(map[string]any); ok {
					out["#/"+key+"/"+name] = sub
				}
			}
		}
	}
	return out
}

func stripAndInlineRefs(node any, defs map[string]map[string]any, depth int) {
	if depth > 12 {
		return
	}
	switch v := node.(type) {
	case map[string]any:
		if ref, ok := v["$ref"].(string); ok {
			delete(v, "$ref")
			if target, found := defs[ref]; found {
				for tk, tv := range target {
					if _, exists := v[tk]; !exists {
						v[tk] = deepCopyValue(tv)
					}
				}
			} else if _, hasType := v["type"]; !hasType {
				v["type"] = "object"
			}
		}
		for _, child := range v {
			stripAndInlineRefs(child, defs, depth+1)
		}
	case []any:
		for _, child := range v {
			stripAndInlineRefs(child, defs, depth+1)
		}
	}
}

func deepCopyValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(tv))
		for k, val := range tv {
			cp[k] = deepCopyValue(val)
		}
		return cp
	case []any:
		cp := make([]any, len(tv))
		for i, val := range tv {
			cp[i] = deepCopyValue(val)
		}
		return cp
	default:
		return v
	}
}

func padKimiToolCallContent(body map[string]any) {
	msgs, ok := body["messages"].([]any)
	if !ok {
		return
	}
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role, _ := m["role"].(string)
		if role != "assistant" {
			continue
		}
		if tcs, ok := m["tool_calls"].([]any); ok && len(tcs) > 0 {
			content, _ := m["content"].(string)
			if strings.TrimSpace(content) == "" {
				m["content"] = " "
			}
		}
	}
}
