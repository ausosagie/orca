// Package translate lets apps use models that don't accept their API format.
//
// Orca has one internal format, Anthropic's Messages, because every provider
// except Google accepts it. Each other format is translated only to and from that
// one. A request isn't translated at all if the model accepts the app's format.
package translate

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// These types are the parts of Gemini's format that can be translated. Decoding
// refuses any other field, because leaving it out could change the answer without
// the app knowing.
type (
	geminiRequest struct {
		Contents          []geminiContent `json:"contents"`
		SystemInstruction geminiContent   `json:"systemInstruction"`
		Tools             []struct {
			FunctionDeclarations []geminiFunction `json:"functionDeclarations"`
		} `json:"tools"`
		ToolConfig struct {
			FunctionCallingConfig struct {
				Mode                 string   `json:"mode"`
				AllowedFunctionNames []string `json:"allowedFunctionNames"`
			} `json:"functionCallingConfig"`
		} `json:"toolConfig"`
		GenerationConfig geminiConfig `json:"generationConfig"`

		// Accepted but not translated.
		SafetySettings any `json:"safetySettings"`
		SessionID      any `json:"sessionId"`
	}

	geminiContent struct {
		Role  string       `json:"role"`
		Parts []geminiPart `json:"parts"`
	}

	geminiPart struct {
		Text             string          `json:"text"`
		InlineData       *geminiData     `json:"inlineData"`
		FunctionCall     *geminiCall     `json:"functionCall"`
		FunctionResponse *geminiResponse `json:"functionResponse"`
		Thought          bool            `json:"thought"`

		ThoughtSignature any `json:"thoughtSignature"` // means nothing to another model
	}

	geminiData struct {
		MimeType    string `json:"mimeType"`
		Data        string `json:"data"`
		DisplayName any    `json:"displayName"` // not translated
	}

	geminiCall struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	}

	geminiResponse struct {
		ID       string                     `json:"id"`
		Name     string                     `json:"name"`
		Response map[string]json.RawMessage `json:"response"`
		Parts    []struct {
			InlineData *geminiData `json:"inlineData"`
		} `json:"parts"`
	}

	geminiFunction struct {
		Name                 string          `json:"name"`
		Description          string          `json:"description"`
		Parameters           json.RawMessage `json:"parameters"`
		ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`

		// Descriptions of the result, which Anthropic's format has no place for.
		Response           any `json:"response"`
		ResponseJSONSchema any `json:"responseJsonSchema"`
	}

	geminiConfig struct {
		MaxOutputTokens    *whole          `json:"maxOutputTokens"`
		Temperature        *json.Number    `json:"temperature"`
		TopP               *json.Number    `json:"topP"`
		TopK               *whole          `json:"topK"`
		StopSequences      []string        `json:"stopSequences"`
		CandidateCount     *whole          `json:"candidateCount"`
		ResponseModalities []string        `json:"responseModalities"`
		ResponseMimeType   string          `json:"responseMimeType"`
		ResponseSchema     json.RawMessage `json:"responseSchema"`
		ResponseJSONSchema json.RawMessage `json:"responseJsonSchema"`
		ThinkingConfig     struct {
			IncludeThoughts bool   `json:"includeThoughts"`
			ThinkingBudget  *whole `json:"thinkingBudget"`
			ThinkingLevel   any    `json:"thinkingLevel"` // the model decides
		} `json:"thinkingConfig"`

		// Hints that Anthropic's format has no place for.
		FrequencyPenalty any `json:"frequencyPenalty"`
		MediaResolution  any `json:"mediaResolution"`
		PresencePenalty  any `json:"presencePenalty"`
		Seed             any `json:"seed"`
	}
)

// whole is a whole number. Google's Python library writes some of them as 40.0,
// which other providers don't accept.
type whole int

// UnmarshalJSON implements json.Unmarshaler.
func (w *whole) UnmarshalJSON(data []byte) error {
	var f float64
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	if f != math.Trunc(f) || math.Abs(f) > math.MaxInt32 {
		return fmt.Errorf("%s is not a whole number that Orca can use", data)
	}
	*w = whole(f)
	return nil
}

// These types are the parts of Anthropic's format that Orca writes.
type (
	request struct {
		Model         string         `json:"model"`
		MaxTokens     *whole         `json:"max_tokens,omitempty"`
		System        string         `json:"system,omitempty"`
		Messages      []message      `json:"messages"`
		Tools         []tool         `json:"tools,omitempty"`
		ToolChoice    *toolChoice    `json:"tool_choice,omitempty"`
		Temperature   *json.Number   `json:"temperature,omitempty"`
		TopP          *json.Number   `json:"top_p,omitempty"`
		TopK          *whole         `json:"top_k,omitempty"`
		StopSequences []string       `json:"stop_sequences,omitempty"`
		Thinking      map[string]any `json:"thinking,omitempty"`
		OutputConfig  map[string]any `json:"output_config,omitempty"`
		Stream        bool           `json:"stream"`
	}

	message struct {
		Role    string  `json:"role"`
		Content []block `json:"content"`
	}

	// block is one of the types below.
	block any

	textBlock struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}

	imageBlock struct {
		Type   string      `json:"type"`
		Source imageSource `json:"source"`
	}

	imageSource struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	}

	callBlock struct {
		Type  string          `json:"type"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}

	resultBlock struct {
		Type    string  `json:"type"`
		CallID  string  `json:"tool_use_id"`
		Content []block `json:"content,omitempty"`
		IsError bool    `json:"is_error,omitempty"`
	}

	tool struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		InputSchema json.RawMessage `json:"input_schema"`
	}

	toolChoice struct {
		Type string `json:"type"`
		Name string `json:"name,omitempty"`
	}
)

// Gemini is a request that an app sent in Gemini's format.
type Gemini struct {
	// Body is the request in Anthropic's format.
	Body []byte

	model    string
	stream   bool
	thoughts bool // whether the app wants to see the model's reasoning
}

// FromGemini translates a request for model, which Gemini's format names in the
// address, like stream. It returns an error if the request asks for something that
// can't be translated. The error can quote the request, so don't log it.
//
// Earlier reasoning is left out, because only the model that wrote it can check
// its signature.
func FromGemini(body []byte, model string, stream bool) (*Gemini, error) {
	var in geminiRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&in); err != nil {
		return nil, fmt.Errorf("this request can't be translated for %s: %w", model, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("request body has more data after the JSON object")
	}
	out := request{Model: model, Stream: stream}
	for _, step := range []func(*geminiRequest, *request) error{addConfig, addSystem, addMessages, addTools} {
		if err := step(&in, &out); err != nil {
			return nil, fmt.Errorf("this request can't be translated for %s: %w", model, err)
		}
	}
	translated, err := encode(out)
	if err != nil {
		return nil, err
	}
	return &Gemini{Body: translated, model: model, stream: stream, thoughts: in.GenerationConfig.ThinkingConfig.IncludeThoughts}, nil
}

func addConfig(in *geminiRequest, out *request) error {
	config := in.GenerationConfig
	if limit := config.MaxOutputTokens; limit != nil && *limit < 1 {
		return fmt.Errorf("maxOutputTokens is %d, want at least 1", *limit)
	}
	if count := config.CandidateCount; count != nil && *count != 1 {
		return errors.New("only one candidate is available")
	}
	for _, kind := range config.ResponseModalities {
		if kind != "TEXT" {
			return fmt.Errorf("responseModalities: only TEXT is available, not %s", kind)
		}
	}
	out.MaxTokens = config.MaxOutputTokens
	out.Temperature = config.Temperature
	out.TopP = config.TopP
	out.TopK = config.TopK
	out.StopSequences = config.StopSequences
	if budget := config.ThinkingConfig.ThinkingBudget; budget != nil && *budget == 0 {
		out.Thinking = map[string]any{"type": "disabled"}
	}

	schema := config.ResponseJSONSchema
	if isMissing(schema) && !isMissing(config.ResponseSchema) {
		converted, err := jsonSchema(config.ResponseSchema)
		if err != nil {
			return fmt.Errorf("responseSchema: %w", err)
		}
		schema = converted
	}
	switch config.ResponseMimeType {
	case "", "text/plain":
	case "application/json":
		if isMissing(schema) {
			return errors.New("a reply in JSON needs a responseJsonSchema")
		}
	default:
		return fmt.Errorf("replies of type %q are not available", config.ResponseMimeType)
	}
	if !isMissing(schema) {
		out.OutputConfig = map[string]any{"format": map[string]any{"type": "json_schema", "schema": schema}}
	}
	return nil
}

func addSystem(in *geminiRequest, out *request) error {
	var texts []string
	for _, part := range in.SystemInstruction.Parts {
		if part.InlineData != nil || part.FunctionCall != nil || part.FunctionResponse != nil {
			return errors.New("systemInstruction can only have text")
		}
		if part.Text != "" && !part.Thought {
			texts = append(texts, part.Text)
		}
	}
	out.System = strings.Join(texts, "\n\n")
	return nil
}

func addMessages(in *geminiRequest, out *request) error {
	calls := toolCalls{used: make(map[string]bool)}
	for _, content := range in.Contents {
		role := "user"
		switch content.Role {
		case "", "user", "function":
		case "model":
			role = "assistant"
		default:
			return fmt.Errorf("role %q is not available", content.Role)
		}
		for _, part := range content.Parts {
			if part.kinds() > 1 {
				return errors.New("a part has more than one kind of content")
			}
			switch {
			case part.FunctionCall != nil:
				if out.lastRole() != "assistant" {
					calls.startMessage()
				}
				call, err := calls.add(part.FunctionCall)
				if err != nil {
					return err
				}
				out.add("assistant", call)
			case part.FunctionResponse != nil:
				result, err := calls.answer(part.FunctionResponse)
				if err != nil {
					return err
				}
				// The Antigravity CLI sends results as if they came from the model.
				out.add("user", result)
			case part.InlineData != nil:
				if role != "user" {
					return errors.New("images from the model are not available")
				}
				image, err := translateImage(part.InlineData)
				if err != nil {
					return err
				}
				out.add(role, image)
			case part.Text != "" && !part.Thought:
				out.add(role, textBlock{Type: "text", Text: part.Text})
			}
		}
	}
	if len(out.Messages) == 0 {
		return errors.New("contents has no text")
	}
	// Results must come before anything else that the user says.
	for _, m := range out.Messages {
		slices.SortStableFunc(m.Content, func(a, b block) int { return resultOrder(a) - resultOrder(b) })
	}
	return nil
}

// kinds returns how many kinds of content p has. Google allows only one.
func (p geminiPart) kinds() int {
	n := 0
	for _, has := range []bool{p.Text != "", p.InlineData != nil, p.FunctionCall != nil, p.FunctionResponse != nil} {
		if has {
			n++
		}
	}
	return n
}

func resultOrder(b block) int {
	if _, ok := b.(resultBlock); ok {
		return 0
	}
	return 1
}

// add adds a block to the last message, or to a new one if that has another role.
func (r *request) add(role string, b block) {
	if r.lastRole() != role {
		r.Messages = append(r.Messages, message{Role: role})
	}
	last := &r.Messages[len(r.Messages)-1]
	last.Content = append(last.Content, b)
}

// lastRole returns the role of the last message, or "" if there is none.
func (r *request) lastRole() string {
	if len(r.Messages) == 0 {
		return ""
	}
	return r.Messages[len(r.Messages)-1].Role
}

// toolCalls gives every tool call an ID, and finds the call that a result belongs
// to. Gemini's format doesn't require IDs, but Anthropic's does.
type toolCalls struct {
	used    map[string]bool // IDs in Anthropic's format
	next    int             // number for the next new ID
	waiting []waitingCall   // calls without a result yet
}

type waitingCall struct {
	geminiID, name string
	id             string // in Anthropic's format
	old            bool   // whether the model has written another message since
}

var validID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// startMessage marks the calls so far as old.
func (c *toolCalls) startMessage() {
	for i := range c.waiting {
		c.waiting[i].old = true
	}
}

func (c *toolCalls) add(call *geminiCall) (callBlock, error) {
	if call.Name == "" {
		return callBlock{}, errors.New("functionCall has no name")
	}
	id := call.ID
	// Counting gives a call the same ID in every request, so that the provider can
	// recognize a conversation that it has cached.
	for ; !validID.MatchString(id) || c.used[id]; c.next++ {
		id = "toolu_" + strconv.Itoa(c.next)
	}
	c.used[id] = true
	c.waiting = append(c.waiting, waitingCall{geminiID: call.ID, name: call.Name, id: id})
	args := call.Args
	if isMissing(args) {
		args = json.RawMessage("{}")
	}
	return callBlock{Type: "tool_use", ID: id, Name: call.Name, Input: args}, nil
}

func (c *toolCalls) answer(result *geminiResponse) (resultBlock, error) {
	i := slices.IndexFunc(c.waiting, func(w waitingCall) bool { return result.ID != "" && w.geminiID == result.ID })
	if i < 0 { // the call or its result has no ID
		i = slices.IndexFunc(c.waiting, func(w waitingCall) bool {
			return !w.old && w.name == result.Name && (result.ID == "" || w.geminiID == "")
		})
	}
	if i < 0 {
		return resultBlock{}, fmt.Errorf("functionResponse for %q has no functionCall before it", result.Name)
	}
	out := resultBlock{Type: "tool_result", CallID: c.waiting[i].id}
	c.waiting = slices.Delete(c.waiting, i, i+1)

	text, isError, err := resultText(result.Response)
	if err != nil {
		return resultBlock{}, err
	}
	if text != "" { // Anthropic refuses empty text
		out.Content = append(out.Content, textBlock{Type: "text", Text: text})
	}
	out.IsError = isError
	for _, part := range result.Parts {
		if part.InlineData == nil {
			continue
		}
		image, err := translateImage(part.InlineData)
		if err != nil {
			return resultBlock{}, err
		}
		out.Content = append(out.Content, image)
	}
	return out, nil
}

// resultText returns a tool's result as text. Google suggests the names "output"
// and "error" for a result that is a single value.
func resultText(response map[string]json.RawMessage) (text string, isError bool, err error) {
	if len(response) == 0 {
		return "", false, nil
	}
	if len(response) == 1 {
		for _, name := range []string{"output", "error"} {
			value, ok := response[name]
			if !ok {
				continue
			}
			if err := json.Unmarshal(value, &text); err != nil {
				text = string(value) // not a string
			}
			return text, name == "error", nil
		}
	}
	data, err := encode(response)
	return string(data), false, err
}

func translateImage(data *geminiData) (imageBlock, error) {
	switch data.MimeType {
	case "image/jpeg", "image/png", "image/webp":
	default:
		return imageBlock{}, fmt.Errorf("files of type %q are not available, only JPEG, PNG and WebP images are", data.MimeType)
	}
	// Google also accepts the kind of base64 that is safe in addresses, and its
	// Python library sends that. Other providers don't accept it.
	standard := strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimRight(data.Data, "="))
	content, err := base64.RawStdEncoding.DecodeString(standard)
	if err != nil {
		return imageBlock{}, fmt.Errorf("image data is not valid: %w", err)
	}
	return imageBlock{Type: "image", Source: imageSource{Type: "base64", MediaType: data.MimeType, Data: base64.StdEncoding.EncodeToString(content)}}, nil
}

func addTools(in *geminiRequest, out *request) error {
	choice := in.ToolConfig.FunctionCallingConfig
	limited := len(choice.AllowedFunctionNames) > 0
	if limited && choice.Mode != "ANY" && choice.Mode != "VALIDATED" {
		return fmt.Errorf("allowedFunctionNames is not available with the mode %q", choice.Mode)
	}
	for _, group := range in.Tools {
		for _, function := range group.FunctionDeclarations {
			if limited && !slices.Contains(choice.AllowedFunctionNames, function.Name) {
				continue
			}
			schema := function.ParametersJSONSchema
			if isMissing(schema) {
				converted, err := jsonSchema(function.Parameters)
				if err != nil {
					return fmt.Errorf("parameters of %q: %w", function.Name, err)
				}
				schema = converted
			}
			out.Tools = append(out.Tools, tool{Name: function.Name, Description: function.Description, InputSchema: schema})
		}
	}
	switch choice.Mode {
	case "", "MODE_UNSPECIFIED", "AUTO", "VALIDATED": // the model decides
	case "ANY":
		if len(out.Tools) == 0 {
			return errors.New("functionCallingConfig requires a function that the request doesn't have")
		}
		out.ToolChoice = &toolChoice{Type: "any"}
		if len(out.Tools) == 1 {
			out.ToolChoice = &toolChoice{Type: "tool", Name: out.Tools[0].Name}
		}
	case "NONE":
		if len(out.Tools) > 0 {
			out.ToolChoice = &toolChoice{Type: "none"}
		}
	default:
		return fmt.Errorf("functionCallingConfig mode %q is not available", choice.Mode)
	}
	return nil
}

// jsonSchema converts Gemini's own kind of schema to JSON Schema. A missing one
// becomes an object without properties.
func jsonSchema(schema json.RawMessage) (json.RawMessage, error) {
	if isMissing(schema) {
		return json.RawMessage(`{"type":"object","properties":{}}`), nil
	}
	decoder := json.NewDecoder(bytes.NewReader(schema))
	decoder.UseNumber() // keeps large numbers exact
	var fields map[string]any
	if err := decoder.Decode(&fields); err != nil {
		return nil, err
	}
	convertSchema(fields)
	return encode(fields)
}

// convertSchema changes a schema in place.
func convertSchema(schema map[string]any) {
	if kind, ok := schema["type"].(string); ok {
		schema["type"] = strings.ToLower(kind)
		if kind == "TYPE_UNSPECIFIED" {
			delete(schema, "type")
		}
	}
	if schema["nullable"] == true {
		if kind, ok := schema["type"]; ok {
			schema["type"] = []any{kind, "null"}
		}
		if values, ok := schema["enum"].([]any); ok {
			schema["enum"] = append(values, nil)
		}
	}
	delete(schema, "nullable")
	delete(schema, "propertyOrdering")
	// Google's names for these have no dollar sign.
	if ref, ok := schema["ref"].(string); ok {
		schema["$ref"] = strings.Replace(ref, "#/defs/", "#/$defs/", 1)
		delete(schema, "ref")
	}
	if defs, ok := schema["defs"]; ok {
		schema["$defs"] = defs
		delete(schema, "defs")
	}
	// Google writes these numbers as text. Other text stays, so that the provider
	// can say what is wrong with it.
	for _, name := range []string{"maxItems", "maxLength", "maxProperties", "minItems", "minLength", "minProperties"} {
		if text, ok := schema[name].(string); ok {
			if n, err := strconv.ParseInt(text, 10, 64); err == nil {
				schema[name] = n
			}
		}
	}
	inner := []any{schema["items"], schema["additionalProperties"]}
	for _, name := range []string{"properties", "$defs"} {
		if named, ok := schema[name].(map[string]any); ok {
			inner = slices.AppendSeq(inner, maps.Values(named))
		}
	}
	for _, name := range []string{"anyOf", "prefixItems"} {
		if options, ok := schema[name].([]any); ok {
			inner = append(inner, options...)
		}
	}
	for _, value := range inner {
		if fields, ok := value.(map[string]any); ok {
			convertSchema(fields)
		}
	}
}

func isMissing(value json.RawMessage) bool {
	return len(value) == 0 || string(value) == "null"
}

// encode returns value as JSON. It doesn't escape characters such as <, which
// would make a prompt look longer than it is.
func encode(value any) ([]byte, error) {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(b.Bytes()), nil
}
