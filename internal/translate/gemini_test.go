package translate

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestFromGemini(t *testing.T) {
	const hi = `"contents":[{"role":"user","parts":[{"text":"Hi"}]}]`
	const hiOut = `"messages":[{"role":"user","content":[{"type":"text","text":"Hi"}]}]`
	const callF = `{"role":"model","parts":[{"functionCall":{"name":"f","id":"c1"}}]}`
	const callFOut = `{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{}}]}`
	result := func(response string) string {
		return `{"contents":[` + callF + `,{"parts":[{"functionResponse":{"name":"f","id":"c1",` + response + `}}]}]}`
	}
	resultOut := func(rest string) string {
		return `{"messages":[` + callFOut + `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1",` + rest + `}]}]}`
	}
	tests := []struct {
		name string
		body string
		want string // without model and stream
	}{
		{name: "text", body: `{` + hi + `}`, want: `{` + hiOut + `}`},
		{name: "no_role", body: `{"contents":[{"parts":[{"text":"Hi"}]}]}`, want: `{` + hiOut + `}`},
		{name: "system", body: `{"systemInstruction":{"role":"user","parts":[{"text":"a"},{"text":"b"}]},` + hi + `}`, want: `{"system":"a\n\nb",` + hiOut + `}`},
		{
			name: "settings",
			body: `{"generationConfig":{"maxOutputTokens":9.0,"temperature":0.5,"topP":0.9,"topK":40.0,"stopSequences":["x"],"candidateCount":1,"responseModalities":["TEXT"],"responseMimeType":"text/plain"},` + hi + `}`,
			want: `{"max_tokens":9,"temperature":0.5,"top_p":0.9,"top_k":40,"stop_sequences":["x"],` + hiOut + `}`,
		},
		{
			name: "hints_are_left_out",
			body: `{"safetySettings":[{}],"sessionId":"1","generationConfig":{"seed":1,"frequencyPenalty":1,"presencePenalty":1,"mediaResolution":"LOW","thinkingConfig":{"thinkingLevel":"HIGH","thinkingBudget":-1}},` + hi + `}`,
			want: `{` + hiOut + `}`,
		},
		{name: "thinking_off", body: `{"generationConfig":{"thinkingConfig":{"thinkingBudget":0}},` + hi + `}`, want: `{"thinking":{"type":"disabled"},` + hiOut + `}`},
		{
			name: "json_schema",
			body: `{"generationConfig":{"responseMimeType":"application/json","responseJsonSchema":{"type":"object"}},` + hi + `}`,
			want: `{"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}},` + hiOut + `}`,
		},
		{
			name: "own_schema",
			body: `{"generationConfig":{"responseSchema":{"type":"ARRAY","items":{"type":"STRING"}}},` + hi + `}`,
			want: `{"output_config":{"format":{"type":"json_schema","schema":{"type":"array","items":{"type":"string"}}}},` + hiOut + `}`,
		},
		{
			name: "image",
			body: `{"contents":[{"parts":[{"text":"See"},{"inlineData":{"mimeType":"image/png","data":"AA==","displayName":"x"}}]}]}`,
			want: `{"messages":[{"role":"user","content":[{"type":"text","text":"See"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}]}`,
		},
		{
			// As Google's Python library sends it.
			name: "image_in_other_base64",
			body: `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"-__-_w"}}]}]}`,
			want: `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"+//+/w=="}}]}]}`,
		},
		{
			name: "earlier_reasoning_is_left_out",
			body: `{"contents":[{"parts":[{"text":"Hi"}]},{"role":"model","parts":[{"text":"Hm","thought":true,"thoughtSignature":"c2ln"},{"text":"Yes","thoughtSignature":"c2ln"}]}]}`,
			want: `{"messages":[{"role":"user","content":[{"type":"text","text":"Hi"}]},{"role":"assistant","content":[{"type":"text","text":"Yes"}]}]}`,
		},
		{
			name: "message_with_only_reasoning",
			body: `{"contents":[{"parts":[{"text":"Hi"}]},{"role":"model","parts":[{"text":"Hm","thought":true}]},{"parts":[{"text":"So?"}]}]}`,
			want: `{"messages":[{"role":"user","content":[{"type":"text","text":"Hi"},{"type":"text","text":"So?"}]}]}`,
		},
		{
			// As the Antigravity CLI sends it. The long number must stay exact.
			name: "result_from_model",
			body: `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","id":"c1","args":{"n":12345678901234567890,"s":"<b>"}},"thoughtSignature":"c2ln"}]},{"role":"model","parts":[{"functionResponse":{"name":"f","id":"c1","response":{"output":"ok"}}}]}]}`,
			want: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"f","input":{"n":12345678901234567890,"s":"<b>"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"text","text":"ok"}]}]}]}`,
		},
		{name: "result_error", body: result(`"response":{"error":"no file"}`), want: resultOut(`"is_error":true,"content":[{"type":"text","text":"no file"}]`)},
		{name: "result_number", body: result(`"response":{"output":12345678901234567890}`), want: resultOut(`"content":[{"type":"text","text":"12345678901234567890"}]`)},
		{name: "result_empty", body: result(`"response":{"output":""}`), want: `{"messages":[` + callFOut + `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1"}]}]}`},
		{name: "result_missing", body: result(`"response":null`), want: `{"messages":[` + callFOut + `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1"}]}]}`},
		{name: "result_object", body: result(`"response":{"error":"x","output":"<y>"}`), want: resultOut(`"content":[{"type":"text","text":"{\"error\":\"x\",\"output\":\"<y>\"}"}]`)},
		{
			name: "result_image",
			body: result(`"response":{"output":"a"},"parts":[{"inlineData":{"mimeType":"image/webp","data":"AA=="}}]`),
			want: resultOut(`"content":[{"type":"text","text":"a"},{"type":"image","source":{"type":"base64","media_type":"image/webp","data":"AA=="}}]`),
		},
		{
			name: "results_come_first",
			body: `{"contents":[` + callF + `,{"parts":[{"text":"Next"},{"functionResponse":{"name":"f","id":"c1","response":{"output":"a"}}}]}]}`,
			want: `{"messages":[` + callFOut + `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"text","text":"a"}]},{"type":"text","text":"Next"}]}]}`,
		},
		{
			name: "calls_without_ids",
			body: `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f"}},{"functionCall":{"name":"g"}},{"functionCall":{"name":"f"}}]},
				{"parts":[{"functionResponse":{"name":"g","response":{"output":"1"}}},{"functionResponse":{"name":"f","response":{"output":"2"}}},{"functionResponse":{"name":"f","response":{"output":"3"}}}]}]}`,
			want: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_0","name":"f","input":{}},{"type":"tool_use","id":"toolu_1","name":"g","input":{}},{"type":"tool_use","id":"toolu_2","name":"f","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"1"}]},{"type":"tool_result","tool_use_id":"toolu_0","content":[{"type":"text","text":"2"}]},{"type":"tool_result","tool_use_id":"toolu_2","content":[{"type":"text","text":"3"}]}]}]}`,
		},
		{
			name: "same_tool_answered_in_another_order",
			body: `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","id":"a"}},{"functionCall":{"name":"f","id":"b"}}]},
				{"parts":[{"functionResponse":{"name":"f","id":"b","response":{"output":"1"}}},{"functionResponse":{"name":"f","id":"a","response":{"output":"2"}}}]}]}`,
			want: `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"f","input":{}},{"type":"tool_use","id":"b","name":"f","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"b","content":[{"type":"text","text":"1"}]},{"type":"tool_result","tool_use_id":"a","content":[{"type":"text","text":"2"}]}]}]}`,
		},
		{
			name: "ids_that_repeat_or_are_not_valid",
			body: `{"contents":[` + callF + `,{"parts":[{"functionResponse":{"name":"f","id":"c1","response":{"output":"1"}}}]},{"role":"model","parts":[{"functionCall":{"name":"f","id":"c1"}},{"functionCall":{"name":"g","id":"x.y"}}]},{"parts":[{"functionResponse":{"name":"f","id":"c1","response":{"output":"2"}}},{"functionResponse":{"name":"g","id":"x.y","response":{"output":"3"}}}]}]}`,
			want: `{"messages":[` + callFOut + `,{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":[{"type":"text","text":"1"}]}]},
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_0","name":"f","input":{}},{"type":"tool_use","id":"toolu_1","name":"g","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_0","content":[{"type":"text","text":"2"}]},{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"3"}]}]}]}`,
		},
		{
			// The first call was never answered.
			name: "result_without_id_after_interrupted_call",
			body: `{"contents":[` + callF + `,{"parts":[{"text":"Stop"}]},{"role":"model","parts":[{"functionCall":{"name":"f","id":"c2"}}]},{"parts":[{"functionResponse":{"name":"f","response":{"output":"1"}}}]}]}`,
			want: `{"messages":[` + callFOut + `,{"role":"user","content":[{"type":"text","text":"Stop"}]},{"role":"assistant","content":[{"type":"tool_use","id":"c2","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c2","content":[{"type":"text","text":"1"}]}]}]}`,
		},
		{
			name: "tools",
			body: `{"tools":[{"functionDeclarations":[{"name":"f","description":"F","parametersJsonSchema":{"type":"object","additionalProperties":false}},{"name":"g","response":{},"responseJsonSchema":{}}]}],` + hi + `}`,
			want: `{"tools":[{"name":"f","description":"F","input_schema":{"type":"object","additionalProperties":false}},{"name":"g","input_schema":{"type":"object","properties":{}}}],` + hiOut + `}`,
		},
		{
			name: "own_schema_in_tool",
			body: `{"tools":[{"functionDeclarations":[{"name":"f","parameters":{"type":"OBJECT","propertyOrdering":["type"],"properties":{"type":{"type":"STRING","nullable":true,"enum":["a"],"maxLength":"5"},"nullable":{"type":"BOOLEAN"},"list":{"type":"ARRAY","minItems":"1","items":{"anyOf":[{"type":"INTEGER"},{"type":"TYPE_UNSPECIFIED"}]}},"pair":{"prefixItems":[{"type":"STRING"}]},"map":{"additionalProperties":{"type":"NUMBER"}},"ref":{"ref":"#/defs/D"}},"defs":{"D":{"type":"STRING"}}}}]}],` + hi + `}`,
			want: `{"tools":[{"name":"f","input_schema":{"type":"object","properties":{"type":{"type":["string","null"],"enum":["a",null],"maxLength":5},"nullable":{"type":"boolean"},"list":{"type":"array","minItems":1,"items":{"anyOf":[{"type":"integer"},{}]}},"pair":{"prefixItems":[{"type":"string"}]},"map":{"additionalProperties":{"type":"number"}},"ref":{"$ref":"#/$defs/D"}},"$defs":{"D":{"type":"string"}}}}],` + hiOut + `}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := FromGemini([]byte(test.body), "maker/model", true)
			if err != nil {
				t.Fatalf("FromGemini(%s): %v", test.body, err)
			}
			want := `{"model":"maker/model","stream":true,` + strings.TrimPrefix(test.want, "{")
			if !reflect.DeepEqual(decode(t, got.Body), decode(t, []byte(want))) {
				t.Errorf("FromGemini(%s)\n got %s\nwant %s", test.body, got.Body, want)
			}
		})
	}
}

func TestFromGeminiToolChoice(t *testing.T) {
	const f, g = `{"name":"f"}`, `{"name":"g"}`
	tests := []struct {
		name       string
		tools      string
		choice     string
		wantTools  int
		wantChoice string // empty if there is none
	}{
		{name: "none_set", tools: f, choice: `{}`, wantTools: 1},
		{name: "auto", tools: f, choice: `{"mode":"AUTO"}`, wantTools: 1},
		{name: "validated", tools: f, choice: `{"mode":"VALIDATED"}`, wantTools: 1},
		{name: "any", tools: f + "," + g, choice: `{"mode":"ANY"}`, wantTools: 2, wantChoice: `{"type":"any"}`},
		{name: "one_allowed", tools: f + "," + g, choice: `{"mode":"ANY","allowedFunctionNames":["g"]}`, wantTools: 1, wantChoice: `{"type":"tool","name":"g"}`},
		{name: "allowed_if_validated", tools: f + "," + g, choice: `{"mode":"VALIDATED","allowedFunctionNames":["g"]}`, wantTools: 1},
		{name: "off", tools: f, choice: `{"mode":"NONE"}`, wantTools: 1, wantChoice: `{"type":"none"}`},
		{name: "off_without_tools", choice: `{"mode":"NONE"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := `{"contents":[{"parts":[{"text":"Hi"}]}],"tools":[{"functionDeclarations":[` + test.tools + `]}],"toolConfig":{"functionCallingConfig":` + test.choice + `}}`
			got, err := FromGemini([]byte(body), "m", false)
			if err != nil {
				t.Fatalf("FromGemini(%s): %v", body, err)
			}
			var out struct {
				Tools      []any           `json:"tools"`
				ToolChoice json.RawMessage `json:"tool_choice"`
			}
			if err := json.Unmarshal(got.Body, &out); err != nil {
				t.Fatal(err)
			}
			if len(out.Tools) != test.wantTools || string(out.ToolChoice) != test.wantChoice {
				t.Errorf("FromGemini(%s) has %d tools and choice %s, want %d and %s", body, len(out.Tools), out.ToolChoice, test.wantTools, test.wantChoice)
			}
		})
	}
}

// Leaving out something that the model needs would change the answer without the
// app knowing.
func TestFromGeminiRefuses(t *testing.T) {
	const hi = `"contents":[{"parts":[{"text":"Hi"}]}]`
	tests := []struct{ name, body, wantErr string }{
		{name: "not_json", body: `{`, wantErr: "unexpected EOF"},
		{name: "second_object", body: `{` + hi + `}{}`, wantErr: "more data"},
		{name: "extra_bracket", body: `{` + hi + `}}`, wantErr: "more data"},
		{name: "unknown_field", body: `{"cachedContent":"x",` + hi + `}`, wantErr: "cachedContent"},
		{name: "web_search", body: `{"tools":[{"googleSearch":{}}],` + hi + `}`, wantErr: "googleSearch"},
		{name: "file_by_address", body: `{"contents":[{"parts":[{"fileData":{}}]}]}`, wantErr: "fileData"},
		{name: "document", body: `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/pdf"}}]}]}`, wantErr: "application/pdf"},
		{name: "document_in_result", body: `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f"}}]},{"parts":[{"functionResponse":{"name":"f","parts":[{"inlineData":{"mimeType":"application/pdf"}}]}}]}]}`, wantErr: "application/pdf"},
		{name: "image_from_model", body: `{"contents":[{"role":"model","parts":[{"inlineData":{"mimeType":"image/png"}}]}]}`, wantErr: "images from the model"},
		{name: "image_in_system", body: `{"systemInstruction":{"parts":[{"inlineData":{"mimeType":"image/png"}}]},` + hi + `}`, wantErr: "only have text"},
		{name: "unknown_role", body: `{"contents":[{"role":"system","parts":[{"text":"Hi"}]}]}`, wantErr: "system"},
		{name: "nothing_to_say", body: `{"contents":[]}`, wantErr: "no text"},
		{name: "result_without_call", body: `{"contents":[{"parts":[{"functionResponse":{"name":"f"}}]}]}`, wantErr: "no functionCall"},
		{name: "result_twice", body: `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f"}}]},{"parts":[{"functionResponse":{"name":"f"}},{"functionResponse":{"name":"f"}}]}]}`, wantErr: "no functionCall"},
		{name: "call_without_name", body: `{"contents":[{"role":"model","parts":[{"functionCall":{}}]}]}`, wantErr: "no name"},
		{name: "no_output", body: `{"generationConfig":{"maxOutputTokens":0},` + hi + `}`, wantErr: "at least 1"},
		{name: "candidates", body: `{"generationConfig":{"candidateCount":2},` + hi + `}`, wantErr: "one candidate"},
		{name: "sound", body: `{"generationConfig":{"responseModalities":["AUDIO"]},` + hi + `}`, wantErr: "AUDIO"},
		{name: "probabilities", body: `{"generationConfig":{"responseLogprobs":true},` + hi + `}`, wantErr: "responseLogprobs"},
		{name: "json_without_schema", body: `{"generationConfig":{"responseMimeType":"application/json"},` + hi + `}`, wantErr: "needs a responseJsonSchema"},
		{name: "enum_reply", body: `{"generationConfig":{"responseMimeType":"text/x.enum"},` + hi + `}`, wantErr: "text/x.enum"},
		{name: "schema_not_an_object", body: `{"tools":[{"functionDeclarations":[{"name":"f","parameters":[]}]}],` + hi + `}`, wantErr: `parameters of "f"`},
		{name: "required_tool_missing", body: `{"toolConfig":{"functionCallingConfig":{"mode":"ANY"}},` + hi + `}`, wantErr: "requires a function"},
		{name: "allowed_without_mode", body: `{"toolConfig":{"functionCallingConfig":{"allowedFunctionNames":["f"]}},` + hi + `}`, wantErr: "allowedFunctionNames"},
		{name: "text_beside_call", body: `{"contents":[{"role":"model","parts":[{"text":"a","functionCall":{"name":"f"}}]}]}`, wantErr: "more than one kind"},
		{name: "text_beside_image", body: `{"contents":[{"parts":[{"text":"a","inlineData":{"mimeType":"image/png"}}]}]}`, wantErr: "more than one kind"},
		{name: "call_beside_result", body: `{"contents":[{"parts":[{"functionCall":{"name":"f"},"functionResponse":{"name":"f"}}]}]}`, wantErr: "more than one kind"},
		{name: "bad_image", body: `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"?"}}]}]}`, wantErr: "image data"},
		{name: "part_of_a_token", body: `{"generationConfig":{"topK":1.5},` + hi + `}`, wantErr: "whole number"},
		{name: "result_with_other_id", body: `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","id":"a"}}]},{"parts":[{"functionResponse":{"name":"f","id":"b"}}]}]}`, wantErr: "no functionCall"},
		{name: "unknown_choice", body: `{"toolConfig":{"functionCallingConfig":{"mode":"NEW"}},` + hi + `}`, wantErr: "NEW"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := FromGemini([]byte(test.body), "m", true)
			if err == nil {
				t.Fatalf("FromGemini(%s) = %s, want an error containing %q", test.body, got.Body, test.wantErr)
			}
			if !strings.Contains(err.Error(), test.wantErr) {
				t.Errorf("FromGemini(%s) = %v, want an error containing %q", test.body, err, test.wantErr)
			}
		})
	}
}

func FuzzFromGemini(f *testing.F) {
	f.Add([]byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{}}}]},{"parts":[{"functionResponse":{"name":"f","response":{"output":1}}}]}]}`))
	f.Add([]byte(`{"contents":[{"parts":[{"text":"Hi"}]}],"tools":[{"functionDeclarations":[{"name":"f","parameters":{"type":"ARRAY","items":{"nullable":true}}}]}]}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		if got, err := FromGemini(body, "m", true); err == nil && !json.Valid(got.Body) {
			t.Errorf("FromGemini(%q) = %q, want valid JSON", body, got.Body)
		}
	})
}

// decode returns JSON as values that can be compared, with exact numbers.
func decode(t *testing.T, data []byte) any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("Decoding %s: %v", data, err)
	}
	return value
}
