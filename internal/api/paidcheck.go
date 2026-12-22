package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// paidImageTokens is more than any provider is known to charge for one image.
	paidImageTokens = 25_000
	// hiddenTokens allows for instructions that providers add to a prompt, such
	// as how to use tools.
	hiddenTokens = 2000
)

// paidFields are the request fields, in either API format, that can't make a
// request cost more than its length and output limit suggest. Others are refused,
// because providers keep adding fields that do, such as backup models, web search
// and faster processing.
var paidFields = map[string]bool{
	"cache_control": true, "context_management": true, "frequency_penalty": true, "logit_bias": true,
	"logprobs": true, "max_completion_tokens": true, "max_tokens": true, "messages": true, "metadata": true,
	"min_p": true, "modalities": true, "model": true, "n": true, "output_config": true,
	"parallel_tool_calls": true, "presence_penalty": true, "prompt_cache_key": true, "provider": true,
	"reasoning": true, "reasoning_effort": true, "repetition_penalty": true, "response_format": true,
	"seed": true, "service_tier": true, "session_id": true, "stop": true, "stop_sequences": true,
	"store": true, "stream": true, "stream_options": true, "system": true, "temperature": true,
	"thinking": true, "tool_choice": true, "tools": true, "top_a": true, "top_k": true,
	"top_logprobs": true, "top_p": true, "user": true, "verbosity": true,
}

// paidMessageFields are the same for each message.
var paidMessageFields = map[string]bool{
	"annotations": true, "content": true, "model": true, "name": true, "reasoning": true, "reasoning_content": true, "reasoning_details": true,
	"refusal": true, "role": true, "tool_call_id": true, "tool_calls": true,
}

// paidSize is how large a paid request can get.
type paidSize struct {
	input     int // most input tokens
	output    int // most output tokens, or 0 if the request doesn't say
	reasoning int // most reasoning tokens, or 0 if the request doesn't say
}

// checkPaidRequest returns the size of a request that Orca would pay for. It
// returns an error if the request could cost more than its size suggests.
func checkPaidRequest(body []byte) (paidSize, error) {
	request, err := decodePaidRequest(body)
	if err != nil {
		return paidSize{}, err
	}
	for name, value := range request {
		if value != nil && !paidFields[name] {
			return paidSize{}, fmt.Errorf("field %q is not available in requests that Orca pays for, because it could add to the cost", name)
		}
	}
	if err := checkPaidOptions(request); err != nil {
		return paidSize{}, err
	}
	if err := checkTools(request); err != nil {
		return paidSize{}, err
	}
	images, err := findImages(request)
	if err != nil {
		return paidSize{}, err
	}
	// Providers disagree about which of these counts.
	output, err := highestLimit(1, request["max_tokens"], request["max_completion_tokens"])
	if err != nil {
		return paidSize{}, err
	}
	reasoning, err := highestLimit(0, field(request["reasoning"], "max_tokens"), field(request["thinking"], "budget_tokens"))
	if err != nil {
		return paidSize{}, err
	}
	return paidSize{input: inputLimit(body, images), output: output, reasoning: reasoning}, nil
}

// decodePaidRequest decodes a request body. It returns an error if a provider
// could read the body differently from Orca.
func decodePaidRequest(body []byte) (map[string]any, error) {
	if !utf8.Valid(body) { // decoding would change its size
		return nil, errors.New("request body is not valid UTF-8")
	}
	if !json.Valid(body) { // also if more data follows the object
		return nil, errors.New("request body is not valid JSON")
	}
	if err := checkUniqueFields(json.NewDecoder(bytes.NewReader(body))); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber() // keeps large numbers exact
	var request map[string]any
	if err := decoder.Decode(&request); err != nil {
		return nil, fmt.Errorf("request body is not a JSON object: %w", err)
	}
	return request, nil
}

// inputLimit returns the most input tokens that a request with these images can
// have. Every token stands for at least one byte, so text can't have more tokens
// than the request has bytes. The data of an image isn't read as text.
func inputLimit(body []byte, found images) int {
	return len(body) - found.bytes + found.count*paidImageTokens + hiddenTokens
}

// checkPaidOptions returns an error if a field has a value that adds to the cost.
func checkPaidOptions(request map[string]any) error {
	for name, allowed := range map[string][]any{
		"n":            {nil, json.Number("1")},
		"service_tier": {nil, "auto", "default", "standard", "standard_only", "flex"},
	} {
		if value := request[name]; !isOneOf(value, allowed) {
			return fmt.Errorf("%s: %v is not available in requests that Orca pays for", name, value)
		}
	}
	if modalities := request["modalities"]; modalities != nil {
		list, ok := modalities.([]any)
		if !ok || slices.ContainsFunc(list, func(kind any) bool { return kind != "text" }) {
			return errors.New("modalities: only text is available in requests that Orca pays for")
		}
	}
	if err := checkToolChoice(request); err != nil {
		return err
	}
	if err := checkFields("provider", request["provider"], providerFields); err != nil {
		return err
	}
	if err := checkFields("reasoning", request["reasoning"], reasoningFields); err != nil {
		return err
	}
	return checkContextEdits(request["context_management"])
}

// providerFields choose which of a model's providers OpenRouter uses. Others
// can replace the rest of the request, including its output limit.
var providerFields = map[string]bool{
	"allow_fallbacks": true, "data_collection": true, "enforce_distillable_text": true, "ignore": true,
	"max_price": true, "only": true, "order": true, "preferred_max_latency": true,
	"preferred_min_throughput": true, "quantizations": true, "require_parameters": true, "sort": true,
	"tee": true, "zdr": true,
}

// reasoningFields change how a model reasons, within the output limit.
var reasoningFields = map[string]bool{
	"effort": true, "enabled": true, "exclude": true, "max_tokens": true, "summary": true,
}

// checkFields returns an error if the value of a request field isn't an object
// with only the allowed fields.
func checkFields(name string, value any, allowed map[string]bool) error {
	if value == nil {
		return nil
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("%s is not an object", name)
	}
	for field := range fields {
		if !allowed[field] {
			return fmt.Errorf("%s: %q is not available in requests that Orca pays for, because it could add to the cost", name, field)
		}
	}
	return nil
}

// checkToolChoice returns an error if a request picks a tool that the provider
// runs. OpenRouter accepts those by name, such as "openrouter:web_search".
func checkToolChoice(request map[string]any) error {
	choice := request["tool_choice"]
	kind := choice
	if _, ok := choice.(map[string]any); ok {
		kind = field(choice, "type")
		if kind == nil {
			return errors.New("tool_choice has no type")
		}
	}
	if !isOneOf(kind, []any{nil, "any", "auto", "custom", "function", "none", "required", "tool"}) {
		return fmt.Errorf("tool_choice: %v is not available in requests that Orca pays for", kind)
	}
	name := toolName(choice)
	if name == nil {
		return nil
	}
	tools, _ := request["tools"].([]any)
	if !slices.ContainsFunc(tools, func(tool any) bool { return isOneOf(name, []any{toolName(tool)}) }) {
		return fmt.Errorf("tool_choice: the request has no tool named %v", name)
	}
	return nil
}

// toolName returns the name in a tool or a tool choice, in either API format, or
// nil if there is none.
func toolName(tool any) any {
	if name := field(tool, "name"); name != nil {
		return name
	}
	return field(field(tool, "function"), "name")
}

// field returns a field of a decoded JSON object, or nil if value isn't an object
// or doesn't have it.
func field(value any, name string) any {
	fields, _ := value.(map[string]any)
	return fields[name]
}

// isOneOf reports whether value is in allowed. Lists and objects never are, and
// comparing those directly would panic.
func isOneOf(value any, allowed []any) bool {
	switch value.(type) {
	case []any, map[string]any:
		return false
	}
	return slices.Contains(allowed, value)
}

// checkContextEdits returns an error unless a request's context management only
// removes old content. Summarizing it instead takes an extra, billed step.
func checkContextEdits(value any) error {
	if value == nil {
		return nil
	}
	errUnknown := errors.New("context_management: only clearing old content is available in requests that Orca pays for")
	management, ok := value.(map[string]any)
	if !ok {
		return errUnknown
	}
	for name, value := range management {
		edits, ok := value.([]any)
		if name != "edits" || !ok {
			return errUnknown
		}
		for _, edit := range edits {
			fields, ok := edit.(map[string]any)
			if !ok {
				return errUnknown
			}
			if kind, ok := fields["type"].(string); !ok || !strings.HasPrefix(kind, "clear_") {
				return errUnknown
			}
		}
	}
	return nil
}

// images says how many images a request has.
type images struct {
	count int
	bytes int // size of their data in the request
}

func (i *images) add(other images) {
	i.count += other.count
	i.bytes += other.bytes
}

// findImages returns the images in a request. It returns an error if there is
// anything else besides text, such as a document or sound, because a small file
// can become a very long prompt.
func findImages(request map[string]any) (images, error) {
	found, err := findContentImages(request["system"])
	if err != nil {
		return images{}, err
	}
	messages, ok := request["messages"].([]any)
	if !ok {
		return images{}, errors.New("messages is not a list")
	}
	for _, message := range messages {
		fields, ok := message.(map[string]any)
		if !ok {
			return images{}, errors.New("messages has an item that is not an object")
		}
		for name, value := range fields {
			if list, ok := value.([]any); ok && len(list) == 0 {
				continue // replies can have empty lists, and apps send those back
			}
			if value != nil && !paidMessageFields[name] {
				return images{}, fmt.Errorf("message field %q is not available in requests that Orca pays for, because it could add to the cost", name)
			}
		}
		more, err := findContentImages(fields["content"])
		if err != nil {
			return images{}, err
		}
		found.add(more)
	}
	return found, nil
}

// findContentImages does the same for the content of one message or tool result.
func findContentImages(content any) (images, error) {
	switch content.(type) {
	case nil, string:
		return images{}, nil
	}
	blocks, ok := content.([]any)
	if !ok {
		return images{}, errors.New("content is not text or a list")
	}
	var found images
	for _, block := range blocks {
		fields, ok := block.(map[string]any)
		if !ok {
			return images{}, errors.New("content has an item that is not an object")
		}
		switch kind := fields["type"]; kind {
		case "text", "thinking", "redacted_thinking", "tool_use":
		case "image", "image_url":
			size, err := imageBytes(fields)
			if err != nil {
				return images{}, err
			}
			found.add(images{count: 1, bytes: size})
		case "tool_result":
			more, err := findContentImages(fields["content"])
			if err != nil {
				return images{}, err
			}
			found.add(more)
		default:
			return images{}, fmt.Errorf("content of type %v is not available in requests that Orca pays for, only text and images are", kind)
		}
	}
	return found, nil
}

// imageBytes returns the size of the data in an image block, or 0 if the block
// only has an address. It returns an error if the data is another kind of file,
// such as a PDF, which could be many pages long.
func imageBytes(block map[string]any) (int, error) {
	if source, ok := block["source"].(map[string]any); ok { // Anthropic's format
		if source["type"] != "base64" {
			return 0, nil
		}
		if kind, ok := source["media_type"].(string); !ok || !strings.HasPrefix(kind, "image/") {
			return 0, fmt.Errorf("image has the type %v", source["media_type"])
		}
		data, _ := source["data"].(string)
		return len(data), nil
	}
	address, _ := block["image_url"].(string)
	if image, ok := block["image_url"].(map[string]any); ok { // OpenAI's format
		address, _ = image["url"].(string)
	}
	if kind, isData := strings.CutPrefix(strings.ToLower(strings.TrimSpace(address)), "data:"); isData {
		if !strings.HasPrefix(kind, "image/") {
			return 0, errors.New("image_url holds a file that is not an image")
		}
		return len(address), nil
	}
	return 0, nil
}

// highestLimit returns the highest of the token limits that are set, or 0 if none
// are. Each must be a whole number from least.
func highestLimit(least int64, limits ...any) (int, error) {
	highest := 0
	for _, value := range limits {
		if value == nil {
			continue
		}
		number, ok := value.(json.Number)
		if !ok {
			return 0, fmt.Errorf("token limit is %v, want a number", value)
		}
		limit, err := number.Int64()
		if err != nil || limit < least {
			return 0, fmt.Errorf("token limit is %s, want a whole number of at least %d", number, least)
		}
		highest = max(highest, int(limit))
	}
	return highest, nil
}
