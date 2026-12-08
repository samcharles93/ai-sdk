package openaichat

import "strings"

// ExtractContent extracts text and reasoning text from an OpenAI-compatible
// message.content or delta.content value, which may be nil, a string, or an
// array of typed content blocks.
func ExtractContent(value any) (text, reasoning string) {
	switch content := value.(type) {
	case string:
		return content, ""
	case []any:
		var textParts, reasoningParts []string
		for _, item := range content {
			switch block := item.(type) {
			case string:
				if block != "" {
					textParts = append(textParts, block)
				}
			case map[string]any:
				extractBlockContent(block, &textParts, &reasoningParts)
			}
		}
		return strings.Join(textParts, ""), strings.Join(reasoningParts, "")
	default:
		return "", ""
	}
}

func extractBlockContent(block map[string]any, textParts, reasoningParts *[]string) {
	blockType, _ := block["type"].(string)
	switch blockType {
	case "", "text", "output_text":
		if s, ok := block["text"].(string); ok && s != "" {
			*textParts = append(*textParts, s)
		}
	case "thinking", "reasoning", "thought":
		if s := extractReasoningBlock(block); s != "" {
			*reasoningParts = append(*reasoningParts, s)
		}
	}
}

func extractReasoningBlock(block map[string]any) string {
	for _, key := range []string{"text", "thinking", "content"} {
		if s, ok := block[key].(string); ok && s != "" {
			return s
		}
	}
	if nested, ok := block["thinking"].([]any); ok {
		t, r := ExtractContent(nested)
		return t + r
	}
	return ""
}
