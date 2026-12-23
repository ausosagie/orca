package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// checkLocalRequest returns an error if a request can't safely go to a local
// model. Ollama passes a provider's own tools, such as web search, to its cloud
// service, even for a model that runs on this device.
func checkLocalRequest(body []byte) error {
	if err := checkUniqueFields(json.NewDecoder(bytes.NewReader(body))); err != nil {
		return err
	}
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		return err
	}
	// LM Studio would load the model that this names, whatever Orca is set to use.
	if len(fieldValues(request, "draft_model")) > 0 {
		return errors.New("draft_model is not available")
	}
	return checkTools(request)
}

// checkTools returns an error if a request has a tool that doesn't run in the
// app. Providers run the others themselves, and may charge for them.
func checkTools(request map[string]any) error {
	for _, value := range fieldValues(request, "tools") {
		tools, ok := value.([]any)
		if !ok && value != nil {
			return errors.New("tools is not a list")
		}
		for _, tool := range tools {
			fields, ok := tool.(map[string]any)
			if !ok {
				return errors.New("tools has an item that is not an object")
			}
			for _, kind := range fieldValues(fields, "type") {
				switch kind {
				case "custom", "function": // run by the app, in either API format
				default:
					return fmt.Errorf("tool type %v is not available with %v, only tools that run in the app are", kind, request["model"])
				}
			}
		}
	}
	return nil
}

// usesTools reports whether a request, in either API format, offers the model any
// tools or contains the result of one.
func usesTools(body []byte) bool {
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		return false
	}
	for _, value := range fieldValues(request, "tools") {
		if tools, ok := value.([]any); ok && len(tools) > 0 {
			return true
		}
	}
	for _, value := range fieldValues(request, "messages") {
		messages, _ := value.([]any) // Ollama refuses any other type
		for _, message := range messages {
			if fields, ok := message.(map[string]any); ok && hasToolResult(fields) {
				return true
			}
		}
	}
	return false
}

// hasToolResult reports whether a message contains the result of a tool.
func hasToolResult(message map[string]any) bool {
	if slices.Contains(fieldValues(message, "role"), any("tool")) { // OpenAI's format
		return true
	}
	for _, content := range fieldValues(message, "content") {
		blocks, _ := content.([]any) // plain text has no results
		for _, block := range blocks {
			if fields, ok := block.(map[string]any); ok && slices.Contains(fieldValues(fields, "type"), any("tool_result")) {
				return true
			}
		}
	}
	return false
}

// isTextOnly reports whether a request in Anthropic's format has nothing but
// text in it. Tools and connected servers are excluded because local models may
// not support them, and because their settings can contain credentials.
func isTextOnly(body []byte) bool {
	if err := checkUniqueFields(json.NewDecoder(bytes.NewReader(body))); err != nil {
		return false
	}
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		return false
	}
	if len(fieldValues(request, "draft_model")) > 0 { // see checkLocalRequest
		return false
	}
	for _, name := range []string{"tools", "mcp_servers"} {
		for _, value := range fieldValues(request, name) {
			if list, ok := value.([]any); !ok || len(list) > 0 {
				return false
			}
		}
	}
	for _, value := range fieldValues(request, "messages") {
		messages, ok := value.([]any)
		if !ok {
			return false
		}
		for _, message := range messages {
			fields, ok := message.(map[string]any)
			if !ok {
				return false
			}
			for _, content := range fieldValues(fields, "content") {
				if !isText(content) {
					return false
				}
			}
		}
	}
	return true
}

// isText reports whether a message's content is a string or a list of text
// blocks.
func isText(content any) bool {
	if _, ok := content.(string); ok {
		return true
	}
	blocks, ok := content.([]any)
	if !ok {
		return false
	}
	for _, block := range blocks {
		if fields, ok := block.(map[string]any); !ok || fields["type"] != "text" {
			return false
		}
	}
	return true
}

// fieldValues returns the value of every field with the given name, ignoring
// case as Ollama does.
func fieldValues(object map[string]any, name string) []any {
	var values []any
	for field, value := range object {
		if strings.EqualFold(field, name) {
			values = append(values, value)
		}
	}
	return values
}

// checkUniqueFields returns an error if any object in the next JSON value repeats
// a field. Programs disagree about which one counts, so a request could look
// harmless to Orca and mean something else to Ollama.
func checkUniqueFields(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	start, ok := token.(json.Delim)
	if !ok {
		return nil // a plain value
	}
	seen := make(map[any]bool)
	for decoder.More() {
		if start == '{' {
			name, err := decoder.Token()
			if err != nil {
				return err
			}
			if seen[name] {
				return fmt.Errorf("field %q is repeated", name)
			}
			seen[name] = true
		}
		if err := checkUniqueFields(decoder); err != nil {
			return err
		}
	}
	_, err = decoder.Token() // the closing bracket
	return err
}
