package translate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
)

// maxUnread limits the memory that one reply can take up. Real replies are far
// shorter.
const maxUnread = 16 << 20

// callSize is a generous allowance for the memory of a tool call, besides its text.
const callSize = 200

// ErrCutOff means that a stream ended before the reply did.
var ErrCutOff = errors.New("the reply was cut off")

// GeminiReply is an http.ResponseWriter that takes a reply in Anthropic's format,
// and sends it to the app in Gemini's. Call Finish once everything has been
// written, unless that failed.
type GeminiReply struct {
	w       http.ResponseWriter
	request *Gemini

	status    int  // 0 until it is known
	streaming bool // whether the reply arrives as a stream
	started   bool // whether the app has received anything
	ended     bool // whether the app has received the end of a stream

	unread []byte // the unfinished line of a stream, or a whole reply so far
	calls  map[int]*partialCall
	done   []replyBlock // finished calls, for the end of a stream
	size   int          // of all calls in a stream, in bytes
	id     string
	usage  replyUsage
	stop   string // why the model stopped
	// badCall says that the model wrote a tool call that isn't valid.
	badCall bool
}

// partialCall is a tool call whose arguments are still arriving.
type partialCall struct {
	id, name string
	args     []byte
}

// replyBlock is a part of a reply in Anthropic's format.
type replyBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Thinking string          `json:"thinking"`
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
}

type replyUsage struct {
	Input      int64 `json:"input_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
	Output     int64 `json:"output_tokens"`
}

// Reply returns a writer that sends the reply to g through w.
func (g *Gemini) Reply(w http.ResponseWriter) *GeminiReply {
	return &GeminiReply{w: w, request: g, calls: make(map[int]*partialCall)}
}

// Header implements http.ResponseWriter.
func (r *GeminiReply) Header() http.Header { return r.w.Header() }

// WriteHeader implements http.ResponseWriter.
func (r *GeminiReply) WriteHeader(status int) {
	if r.status != 0 {
		return
	}
	if status < 200 { // the real status is still to come
		r.w.WriteHeader(status)
		return
	}
	r.status = status
	kind, _, err := mime.ParseMediaType(r.w.Header().Get("Content-Type"))
	r.streaming = err == nil && kind == "text/event-stream" && status < 400
	r.w.Header().Del("Content-Length") // the translated reply has another length
	if r.streaming && r.request.stream {
		r.started = true
		r.w.WriteHeader(status)
	} // else the reply is sent by Finish, once it is known to be valid
}

// Write implements http.ResponseWriter.
func (r *GeminiReply) Write(p []byte) (int, error) {
	r.WriteHeader(http.StatusOK) // does nothing if the status is known
	if len(r.unread)+len(p) > maxUnread {
		return 0, errors.New("the reply is too long to translate")
	}
	r.unread = append(r.unread, p...)
	if !r.started {
		return len(p), nil
	}
	for {
		line, rest, ok := bytes.Cut(r.unread, []byte("\n"))
		if !ok {
			return len(p), nil
		}
		r.unread = rest
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue // an event name, a comment or an empty line
		}
		if err := r.readEvent(bytes.TrimSpace(data)); err != nil {
			return 0, err
		}
	}
}

// FlushError lets http.ResponseController send streamed replies on immediately.
func (r *GeminiReply) FlushError() error {
	if !r.started {
		return nil // flushing would send a status before it is known
	}
	return http.NewResponseController(r.w).Flush()
}

// Finish sends what couldn't be sent before the reply was complete. It returns
// ErrCutOff if a stream has no end. The caller must then break the connection,
// because the app would otherwise take the reply for a whole one.
func (r *GeminiReply) Finish() error {
	if r.started && !r.ended {
		return ErrCutOff
	}
	if r.started || r.status == 0 {
		return nil
	}
	if r.status >= 400 {
		WriteGeminiError(r.w, r.status, errorMessage(r.unread, r.status))
		return nil
	}
	reply, err := r.wholeReply()
	if err != nil {
		WriteGeminiError(r.w, http.StatusBadGateway, "the model's reply could not be read: "+err.Error())
		return nil
	}
	if r.request.stream {
		r.w.Header().Set("Content-Type", "text/event-stream")
		reply = fmt.Appendf(nil, "data: %s\r\n\r\n", reply)
	} else {
		r.w.Header().Set("Content-Type", "application/json")
	}
	r.w.WriteHeader(r.status)
	_, _ = r.w.Write(reply) // fails only if the app has gone
	return nil
}

// wholeReply translates a reply that isn't a stream.
func (r *GeminiReply) wholeReply() ([]byte, error) {
	if r.streaming {
		return nil, errors.New("it is a stream, and the app didn't ask for one")
	}
	var in struct {
		ID         string       `json:"id"`
		Type       string       `json:"type"`
		Content    []replyBlock `json:"content"`
		StopReason string       `json:"stop_reason"`
		Usage      replyUsage   `json:"usage"`
	}
	if err := json.Unmarshal(r.unread, &in); err != nil {
		return nil, err
	}
	if in.Type == "error" { // some proxies send errors with status 200
		return nil, errors.New(errorMessage(r.unread, http.StatusBadGateway))
	}
	if in.Type != "message" {
		return nil, errors.New("it is not a message")
	}
	r.id, r.stop, r.usage = in.ID, in.StopReason, in.Usage
	var parts []any
	for _, b := range in.Content {
		if part := r.part(b); part != nil {
			parts = append(parts, part)
		}
	}
	return encode(r.lastReply(parts))
}

// readEvent translates one event of a stream.
func (r *GeminiReply) readEvent(data []byte) error {
	if r.ended {
		return nil
	}
	var event struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			ID    string     `json:"id"`
			Usage replyUsage `json:"usage"`
		} `json:"message"`
		Block replyBlock `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return fmt.Errorf("read an event of the reply: %w", err)
	}
	switch event.Type {
	case "message_start":
		r.id, r.usage = event.Message.ID, event.Message.Usage
	case "content_block_start":
		if event.Block.Type != "tool_use" {
			return r.sendPart(event.Block)
		}
		call := &partialCall{id: event.Block.ID, name: event.Block.Name}
		if input := event.Block.Input; !isMissing(input) && string(input) != "{}" {
			call.args = input
		}
		r.calls[event.Index] = call
		return r.grow(callSize + len(call.id) + len(call.name) + len(call.args))
	case "content_block_delta":
		if event.Delta.Type != "input_json_delta" {
			return r.sendPart(replyBlock{Type: strings.TrimSuffix(event.Delta.Type, "_delta"), Text: event.Delta.Text, Thinking: event.Delta.Thinking})
		}
		call := r.calls[event.Index]
		if call == nil {
			return errors.New("the reply has arguments without a tool call")
		}
		call.args = append(call.args, event.Delta.PartialJSON...)
		return r.grow(len(event.Delta.PartialJSON))
	case "content_block_stop":
		call := r.calls[event.Index]
		if call == nil {
			return nil
		}
		delete(r.calls, event.Index)
		// The app may run a call as soon as it arrives, so it must not get one before
		// it is certain that the output limit didn't cut it off.
		r.done = append(r.done, replyBlock{Type: "tool_use", ID: call.id, Name: call.name, Input: call.args})
	case "message_delta":
		if event.Delta.StopReason != "" {
			r.stop = event.Delta.StopReason
		}
		if !isMissing(event.Usage) {
			// This keeps the counts that the event leaves out.
			if err := json.Unmarshal(event.Usage, &r.usage); err != nil {
				return fmt.Errorf("read the usage in the reply: %w", err)
			}
		}
	case "message_stop":
		// Not sooner, because an app can disconnect once it knows that the model has
		// stopped, and Orca must see the whole reply to know its cost.
		r.badCall = r.badCall || len(r.calls) > 0
		for _, call := range r.done {
			if err := r.sendPart(call); err != nil {
				return err
			}
		}
		r.ended = true
		return r.send(r.lastReply(nil))
	case "error":
		r.ended = true
		return r.send(geminiError(http.StatusInternalServerError, errorMessage(data, http.StatusInternalServerError)))
	}
	return nil // such as a ping
}

// grow counts memory that a stream's tool calls take up, and limits it.
func (r *GeminiReply) grow(size int) error {
	r.size += size
	if r.size > maxUnread {
		return errors.New("the reply is too long to translate")
	}
	return nil
}

// sendPart sends one part of a stream, unless there is nothing in it.
func (r *GeminiReply) sendPart(b replyBlock) error {
	part := r.part(b)
	if part == nil {
		return nil
	}
	return r.send(r.reply(map[string]any{"content": modelContent([]any{part})}))
}

// part returns a block in Gemini's format, or nil if the app shouldn't get it.
func (r *GeminiReply) part(b replyBlock) any {
	switch b.Type {
	case "text":
		if b.Text != "" {
			return map[string]any{"text": b.Text}
		}
	case "thinking":
		if b.Thinking != "" && r.request.thoughts {
			return map[string]any{"text": b.Thinking, "thought": true}
		}
	case "tool_use":
		args := b.Input
		if isMissing(args) {
			args = json.RawMessage("{}")
		}
		if r.stop == "max_tokens" && string(args) == "{}" {
			return nil // the arguments may have been cut off
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(args, &fields); err != nil || b.Name == "" {
			r.badCall = true
			return nil
		}
		return map[string]any{"functionCall": map[string]any{"id": b.ID, "name": b.Name, "args": args}}
	}
	return nil
}

// lastReply returns the end of a reply, which says why the model stopped.
func (r *GeminiReply) lastReply(parts []any) map[string]any {
	if len(parts) == 0 {
		parts = []any{map[string]any{"text": ""}} // as Google does
	}
	candidate := map[string]any{"content": modelContent(parts), "finishReason": finishReason(r.stop)}
	if r.badCall && r.stop != "max_tokens" { // that limit can cut a call off
		candidate["finishReason"] = "MALFORMED_FUNCTION_CALL"
		candidate["finishMessage"] = "The model wrote a function call that is not valid."
	}
	reply := r.reply(candidate)
	u := r.usage
	prompt := u.Input + u.CacheRead + u.CacheWrite
	reply["usageMetadata"] = map[string]any{
		"promptTokenCount":        prompt,
		"cachedContentTokenCount": u.CacheRead,
		"candidatesTokenCount":    u.Output,
		"totalTokenCount":         prompt + u.Output,
	}
	return reply
}

func (r *GeminiReply) reply(candidate map[string]any) map[string]any {
	candidate["index"] = 0
	return map[string]any{"candidates": []any{candidate}, "modelVersion": r.request.model, "responseId": r.id}
}

func modelContent(parts []any) map[string]any {
	return map[string]any{"role": "model", "parts": parts}
}

// send writes one event of a stream in Gemini's format.
func (r *GeminiReply) send(event any) error {
	data, err := encode(event)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(r.w, "data: %s\r\n\r\n", data)
	return err
}

// finishReason returns Gemini's name for the reason that a model stopped.
func finishReason(stop string) string {
	switch stop {
	case "end_turn", "stop_sequence", "tool_use":
		return "STOP"
	case "max_tokens", "model_context_window_exceeded":
		return "MAX_TOKENS"
	case "refusal":
		return "SAFETY"
	}
	return "OTHER"
}

// errorMessage returns the message in an error from a provider.
func errorMessage(body []byte, status int) string {
	var reply struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &reply); err != nil || reply.Error.Message == "" {
		return fmt.Sprintf("the model failed with status %d", status)
	}
	return reply.Error.Message
}

// WriteGeminiError sends an error in Gemini's format.
func WriteGeminiError(w http.ResponseWriter, status int, message string) {
	if status == 529 { // Anthropic's own code for an overloaded model
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Encoding strings can't fail. A write error means the app has gone, and
	// there is no one left to tell.
	_ = json.NewEncoder(w).Encode(geminiError(status, message))
}

func geminiError(status int, message string) map[string]any {
	name := "UNKNOWN"
	switch status {
	case http.StatusBadRequest:
		name = "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		name = "UNAUTHENTICATED"
	case http.StatusPaymentRequired:
		name = "FAILED_PRECONDITION"
	case http.StatusForbidden:
		name = "PERMISSION_DENIED"
	case http.StatusNotFound:
		name = "NOT_FOUND"
	case http.StatusTooManyRequests:
		name = "RESOURCE_EXHAUSTED"
	case http.StatusInternalServerError:
		name = "INTERNAL"
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		name = "UNAVAILABLE"
	case http.StatusGatewayTimeout:
		name = "DEADLINE_EXCEEDED"
	}
	return map[string]any{"error": map[string]any{"code": status, "message": message, "status": name}}
}
