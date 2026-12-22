package translate

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// translatedRequest returns a request whose replies can be translated.
func translatedRequest(t *testing.T, stream, thoughts bool) *Gemini {
	t.Helper()
	config := `{}`
	if thoughts {
		config = `{"thinkingConfig":{"includeThoughts":true}}`
	}
	g, err := FromGemini([]byte(`{"contents":[{"parts":[{"text":"Hi"}]}],"generationConfig":`+config+`}`), "maker/model", stream)
	if err != nil {
		t.Fatalf("FromGemini: %v", err)
	}
	return g
}

// write sends a reply through g in pieces of size bytes.
func write(t *testing.T, g *Gemini, status int, contentType, reply string, size int) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	w := g.Reply(recorder)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", "1") // of the reply before it is translated
	w.WriteHeader(status)
	for len(reply) > 0 {
		n := min(size, len(reply))
		if _, err := w.Write([]byte(reply[:n])); err != nil {
			t.Fatalf("Write: %v", err)
		}
		reply = reply[n:]
	}
	if err := w.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	return recorder
}

// events returns the events of a stream in Gemini's format.
func events(t *testing.T, stream string) []any {
	t.Helper()
	var list []any
	for event := range strings.SplitSeq(strings.TrimSuffix(stream, "\r\n\r\n"), "\r\n\r\n") {
		data, ok := strings.CutPrefix(event, "data: ")
		if !ok {
			t.Fatalf("Event %q doesn't start with data", event)
		}
		list = append(list, decode(t, []byte(data)))
	}
	return list
}

// partEvent returns an event with one part of a reply.
func partEvent(part string) string {
	return `{"candidates":[{"index":0,"content":{"role":"model","parts":[` + part + `]}}],"modelVersion":"maker/model","responseId":"m1"}`
}

// endEvent returns the last event of a reply that took 10 tokens in and 5 out.
func endEvent(reason string) string {
	return `{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":""}]},"finishReason":"` + reason + `"}],"modelVersion":"maker/model","responseId":"m1",
		"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":3,"candidatesTokenCount":5,"totalTokenCount":15}}`
}

const (
	replyStart = `event: message_start
data: {"type":"message_start","message":{"id":"m1","usage":{"input_tokens":6,"cache_read_input_tokens":3,"cache_creation_input_tokens":1,"output_tokens":1}}}

`
	callStart = `data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"c1","name":"f","input":{}}}

`
)

func delta(fields string) string {
	return `data: {"type":"content_block_delta","index":1,"delta":{` + fields + "}}\n\n"
}

func stopFor(reason string) string {
	return `data: {"type":"message_delta","delta":{"stop_reason":"` + reason + `"},"usage":{"output_tokens":5}}` + "\n\n" + `data: {"type":"message_stop"}` + "\n\n"
}

func TestStream(t *testing.T) {
	const blockStop = `data: {"type":"content_block_stop","index":1}` + "\n\n"
	text := delta(`"type":"text_delta","text":"a <b>"`)
	args := delta(`"type":"input_json_delta","partial_json":"{\"n\":12345678901"`) + delta(`"type":"input_json_delta","partial_json":"234567890}"`)
	thinking := delta(`"type":"thinking_delta","thinking":"Hm"`) + delta(`"type":"signature_delta","signature":"s"`)
	badCallEnd := strings.Replace(endEvent("MALFORMED_FUNCTION_CALL"), `"finishReason"`, `"finishMessage":"The model wrote a function call that is not valid.","finishReason"`, 1)
	tests := []struct {
		name     string
		thoughts bool
		stream   string
		want     []string
	}{
		{name: "text", stream: replyStart + ": comment\n\nevent: ping\ndata: {\"type\":\"ping\"}\n\n" + text + blockStop + stopFor("end_turn"), want: []string{partEvent(`{"text":"a <b>"}`), endEvent("STOP")}},
		{name: "text_at_start", stream: replyStart + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"a"}}` + "\n\n" + stopFor("stop_sequence"), want: []string{partEvent(`{"text":"a"}`), endEvent("STOP")}},
		{name: "windows_line_endings", stream: strings.ReplaceAll(replyStart+text+stopFor("end_turn"), "\n", "\r\n"), want: []string{partEvent(`{"text":"a <b>"}`), endEvent("STOP")}},
		{name: "thoughts", thoughts: true, stream: replyStart + thinking + text + stopFor("end_turn"), want: []string{partEvent(`{"text":"Hm","thought":true}`), partEvent(`{"text":"a <b>"}`), endEvent("STOP")}},
		{name: "unwanted_thoughts", stream: replyStart + thinking + text + stopFor("end_turn"), want: []string{partEvent(`{"text":"a <b>"}`), endEvent("STOP")}},
		{name: "call", stream: replyStart + callStart + args + blockStop + stopFor("tool_use"), want: []string{partEvent(`{"functionCall":{"id":"c1","name":"f","args":{"n":12345678901234567890}}}`), endEvent("STOP")}},
		{name: "call_without_arguments", stream: replyStart + callStart + blockStop + stopFor("tool_use"), want: []string{partEvent(`{"functionCall":{"id":"c1","name":"f","args":{}}}`), endEvent("STOP")}},
		{
			name: "calls_that_overlap",
			stream: replyStart + callStart + strings.NewReplacer(`"index":1`, `"index":2`, "c1", "c2").Replace(callStart) + args +
				strings.ReplaceAll(blockStop, `"index":1`, `"index":2`) + blockStop + stopFor("tool_use"),
			want: []string{partEvent(`{"functionCall":{"id":"c2","name":"f","args":{}}}`), partEvent(`{"functionCall":{"id":"c1","name":"f","args":{"n":12345678901234567890}}}`), endEvent("STOP")},
		},
		{name: "output_limit", stream: replyStart + text + stopFor("max_tokens"), want: []string{partEvent(`{"text":"a <b>"}`), endEvent("MAX_TOKENS")}},
		{name: "call_cut_by_limit", stream: replyStart + callStart + delta(`"type":"input_json_delta","partial_json":"{"`) + blockStop + stopFor("max_tokens"), want: []string{endEvent("MAX_TOKENS")}},
		{name: "refusal", stream: replyStart + stopFor("refusal"), want: []string{endEvent("SAFETY")}},
		{name: "unknown_reason", stream: replyStart + stopFor("new"), want: []string{endEvent("OTHER")}},
		{
			name:   "bad_call",
			stream: replyStart + callStart + delta(`"type":"input_json_delta","partial_json":"{\"a\":"`) + blockStop + stopFor("tool_use"),
			want:   []string{badCallEnd},
		},
		{
			name:   "error",
			stream: replyStart + text + `data: {"type":"error","error":{"type":"overloaded_error","message":"Busy"}}` + "\n\n" + stopFor("end_turn"),
			want:   []string{partEvent(`{"text":"a <b>"}`), `{"error":{"code":500,"message":"Busy","status":"INTERNAL"}}`},
		},
		{name: "call_at_once", stream: replyStart + strings.Replace(callStart, `"input":{}`, `"input":{"n":1}`, 1) + blockStop + stopFor("tool_use"), want: []string{partEvent(`{"functionCall":{"id":"c1","name":"f","args":{"n":1}}}`), endEvent("STOP")}},
		// The app would run it without its arguments.
		{name: "call_cut_before_arguments", stream: replyStart + callStart + blockStop + stopFor("max_tokens"), want: []string{endEvent("MAX_TOKENS")}},
		{name: "call_without_end", stream: replyStart + callStart + args + stopFor("tool_use"), want: []string{badCallEnd}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, size := range []int{1, 7, len(test.stream)} {
				resp := write(t, translatedRequest(t, true, test.thoughts), http.StatusOK, "text/event-stream; charset=utf-8", test.stream, size)
				var want []any
				for _, event := range test.want {
					want = append(want, decode(t, []byte(event)))
				}
				if got := events(t, resp.Body.String()); !reflect.DeepEqual(got, want) {
					t.Errorf("In pieces of %d bytes, stream = %s\nwant %s", size, resp.Body, strings.Join(test.want, "\n"))
				}
				if got := resp.Header().Get("Content-Length"); got != "" {
					t.Errorf("Content-Length = %q, want none", got)
				}
			}
		})
	}
}

// Orca must read the whole reply to know its cost, and an app may disconnect once
// it knows that the model has stopped.
func TestStreamEndsLast(t *testing.T) {
	recorder := httptest.NewRecorder()
	w := translatedRequest(t, true, false).Reply(recorder)
	w.Header().Set("Content-Type", "text/event-stream")
	beforeEnd, end, _ := strings.Cut(replyStart+stopFor("end_turn"), `data: {"type":"message_stop"}`)
	if _, err := w.Write([]byte(beforeEnd)); err != nil {
		t.Fatal(err)
	}
	if got := recorder.Body.String(); strings.Contains(got, "finishReason") {
		t.Errorf("Stream before the last event = %s, want no finishReason", got)
	}
	if _, err := w.Write([]byte(`data: {"type":"message_stop"}` + end)); err != nil {
		t.Fatal(err)
	}
	if got := recorder.Body.String(); !strings.Contains(got, "finishReason") {
		t.Errorf("Stream after the last event = %s, want a finishReason", got)
	}
}

// The app would otherwise take half a reply for a whole one.
func TestStreamWithoutEnd(t *testing.T) {
	for name, stream := range map[string]string{
		"empty":       "",
		"after_text":  replyStart + delta(`"type":"text_delta","text":"a"`),
		"before_stop": strings.TrimSuffix(replyStart+stopFor("end_turn"), `data: {"type":"message_stop"}`+"\n\n"),
	} {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			w := translatedRequest(t, true, false).Reply(recorder)
			w.Header().Set("Content-Type", "text/event-stream")
			if _, err := w.Write([]byte(stream)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if err := w.Finish(); !errors.Is(err, ErrCutOff) {
				t.Errorf("Finish = %v, want %v", err, ErrCutOff)
			}
			if got := recorder.Body.String(); strings.Contains(got, "finishReason") {
				t.Errorf("Stream = %s, want no finishReason", got)
			}
		})
	}
}

// One reply must not use up the memory of the device.
func TestStreamWithManyCalls(t *testing.T) {
	big := strings.Repeat("a", 1<<20)
	for name, event := range map[string]string{
		"large_inputs": strings.Replace(callStart, `"input":{}`, `"input":{"a":"`+big+`"}`, 1),
		"large_deltas": callStart + delta(`"type":"input_json_delta","partial_json":"`+big+`"`),
		"many_calls":   strings.Repeat(callStart, 1000),
	} {
		t.Run(name, func(t *testing.T) {
			w := translatedRequest(t, true, false).Reply(httptest.NewRecorder())
			w.Header().Set("Content-Type", "text/event-stream")
			for range 100 {
				if _, err := w.Write([]byte(event)); err != nil {
					return
				}
			}
			t.Error("Write accepted all tool calls, want an error")
		})
	}
}

func TestStreamThatIsNotValid(t *testing.T) {
	for name, stream := range map[string]string{
		"not_json":               "data: {\n",
		"arguments_without_call": delta(`"type":"input_json_delta","partial_json":"{"`),
		"too_long":               strings.Repeat("a", maxUnread+1),
	} {
		t.Run(name, func(t *testing.T) {
			w := translatedRequest(t, true, false).Reply(httptest.NewRecorder())
			w.Header().Set("Content-Type", "text/event-stream")
			if _, err := w.Write([]byte(stream)); err == nil {
				t.Errorf("Write(%.100q) succeeded, want an error", stream)
			}
		})
	}
}

func TestWholeReply(t *testing.T) {
	const reply = `{"id":"m1","type":"message","content":[{"type":"thinking","thinking":"Hm"},{"type":"text","text":"a"},{"type":"tool_use","id":"c1","name":"f","input":{"n":1}}],
		"stop_reason":"tool_use","usage":{"input_tokens":6,"cache_read_input_tokens":3,"cache_creation_input_tokens":1,"output_tokens":5}}`
	want := strings.Replace(endEvent("STOP"), `{"text":""}`, `{"text":"Hm","thought":true},{"text":"a"},{"functionCall":{"id":"c1","name":"f","args":{"n":1}}}`, 1)
	t.Run("whole", func(t *testing.T) {
		resp := write(t, translatedRequest(t, false, true), http.StatusOK, "application/json", reply, 10)
		if got := decode(t, resp.Body.Bytes()); resp.Code != http.StatusOK || !reflect.DeepEqual(got, decode(t, []byte(want))) {
			t.Errorf("Reply = %d %s, want 200 %s", resp.Code, resp.Body, want)
		}
	})
	// The app expects events, even if the model didn't send any.
	t.Run("as_stream", func(t *testing.T) {
		resp := write(t, translatedRequest(t, true, true), http.StatusOK, "application/json", reply, 10)
		if got := events(t, resp.Body.String()); len(got) != 1 || !reflect.DeepEqual(got[0], decode(t, []byte(want))) {
			t.Errorf("Reply = %s, want one event: %s", resp.Body, want)
		}
		if got := resp.Header().Get("Content-Type"); got != "text/event-stream" {
			t.Errorf("Content-Type = %q, want text/event-stream", got)
		}
	})
}

func TestErrorReplies(t *testing.T) {
	const anthropicError = `{"type":"error","error":{"type":"x","message":"Too busy"}}`
	tests := []struct {
		name        string
		status      int
		contentType string
		reply       string
		wantStatus  int
		want        string
	}{
		{name: "busy", status: 429, contentType: "application/json", reply: anthropicError, wantStatus: 429, want: `{"error":{"code":429,"message":"Too busy","status":"RESOURCE_EXHAUSTED"}}`},
		{name: "overloaded", status: 529, contentType: "application/json", reply: anthropicError, wantStatus: 503, want: `{"error":{"code":503,"message":"Too busy","status":"UNAVAILABLE"}}`},
		{name: "as_stream", status: 400, contentType: "text/event-stream", reply: anthropicError, wantStatus: 400, want: `{"error":{"code":400,"message":"Too busy","status":"INVALID_ARGUMENT"}}`},
		{name: "not_json", status: 502, contentType: "text/html", reply: "<html>", wantStatus: 502, want: `{"error":{"code":502,"message":"the model failed with status 502","status":"UNAVAILABLE"}}`},
		{name: "unwanted_stream", status: 200, contentType: "text/event-stream", reply: replyStart, wantStatus: 502, want: `{"error":{"code":502,"message":"the model's reply could not be read: it is a stream, and the app didn't ask for one","status":"UNAVAILABLE"}}`},
		{name: "cut_off", status: 200, contentType: "application/json", reply: `{"type":"message",`, wantStatus: 502, want: `{"error":{"code":502,"message":"the model's reply could not be read: unexpected end of JSON input","status":"UNAVAILABLE"}}`},
		{name: "error_with_status_200", status: 200, contentType: "application/json", reply: anthropicError, wantStatus: 502, want: `{"error":{"code":502,"message":"the model's reply could not be read: Too busy","status":"UNAVAILABLE"}}`},
		{name: "not_a_message", status: 200, contentType: "application/json", reply: `{}`, wantStatus: 502, want: `{"error":{"code":502,"message":"the model's reply could not be read: it is not a message","status":"UNAVAILABLE"}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resp := write(t, translatedRequest(t, false, false), test.status, test.contentType, test.reply, 10)
			if got := decode(t, resp.Body.Bytes()); resp.Code != test.wantStatus || !reflect.DeepEqual(got, decode(t, []byte(test.want))) {
				t.Errorf("Reply = %d %s, want %d %s", resp.Code, resp.Body, test.wantStatus, test.want)
			}
		})
	}
}

// Without a status, the app has disconnected or the reply is still to come.
func TestNothingIsSentTooSoon(t *testing.T) {
	recorder := httptest.NewRecorder()
	w := translatedRequest(t, false, false).Reply(recorder)
	w.WriteHeader(http.StatusTooManyRequests)
	if err := w.FlushError(); err != nil {
		t.Errorf("FlushError: %v", err)
	}
	if recorder.Flushed {
		t.Error("FlushError sent the reply before it was complete")
	}
	recorder = httptest.NewRecorder()
	if err := translatedRequest(t, true, false).Reply(recorder).Finish(); err != nil {
		t.Errorf("Finish without a reply: %v", err)
	}
	if recorder.Body.Len() > 0 {
		t.Errorf("Finish without a reply sent %q, want nothing", recorder.Body)
	}
}

func FuzzStream(f *testing.F) {
	f.Add(replyStart + callStart + delta(`"type":"input_json_delta","partial_json":"{}"`) + stopFor("tool_use"))
	g, err := FromGemini([]byte(`{"contents":[{"parts":[{"text":"Hi"}]}]}`), "m", true)
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, stream string) {
		w := g.Reply(httptest.NewRecorder())
		w.Header().Set("Content-Type", "text/event-stream")
		// These may fail, but must not panic.
		_, _ = w.Write([]byte(stream))
		_ = w.Finish()
	})
}
