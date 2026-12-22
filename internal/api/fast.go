package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ausosagie/orca/internal/lmstudio"
	"github.com/ausosagie/orca/internal/ollama"
	"github.com/ausosagie/orca/internal/router"
)

type localSpeed struct {
	tokensPerSecond float64
	loadTime        time.Duration
}

type localModelInfo struct {
	id            string // instance ID to send, or "" to use the configured model name
	contextTokens int
}

type localBackend interface {
	ContextLength(ctx context.Context, model string) (localModelInfo, error)
	LoadedContextLength(ctx context.Context, model string) (localModelInfo, bool, error)
	MeasureSpeed(ctx context.Context, model string) (localSpeed, error)
	// reloadsOnContextChange reports whether the runtime reloads an already-loaded
	// model when another app loaded it with a different context length.
	reloadsOnContextChange() bool
}

type ollamaBackend struct {
	client *ollama.Client
}

func (b ollamaBackend) ContextLength(ctx context.Context, model string) (localModelInfo, error) {
	length, err := b.client.ContextLength(ctx, model)
	if err != nil {
		return localModelInfo{}, err
	}
	return localModelInfo{contextTokens: length}, nil
}

func (b ollamaBackend) LoadedContextLength(ctx context.Context, model string) (localModelInfo, bool, error) {
	length, ok, err := b.client.LoadedContextLength(ctx, model)
	if err != nil || !ok {
		return localModelInfo{}, ok, err
	}
	return localModelInfo{contextTokens: length}, true, nil
}

func (b ollamaBackend) MeasureSpeed(ctx context.Context, model string) (localSpeed, error) {
	speed, err := b.client.MeasureSpeed(ctx, model)
	if err != nil {
		return localSpeed{}, err
	}
	return localSpeed{tokensPerSecond: speed.TokensPerSecond, loadTime: speed.LoadTime}, nil
}

func (b ollamaBackend) reloadsOnContextChange() bool { return true }

type lmstudioBackend struct {
	client *lmstudio.Client
}

func (b lmstudioBackend) ContextLength(ctx context.Context, model string) (localModelInfo, error) {
	inst, err := b.client.EnsureLoaded(ctx, model)
	if err != nil {
		return localModelInfo{}, err
	}
	return localModelInfo{id: inst.ID, contextTokens: inst.ContextLength}, nil
}

func (b lmstudioBackend) LoadedContextLength(ctx context.Context, model string) (localModelInfo, bool, error) {
	inst, ok, err := b.client.LoadedInstance(ctx, model)
	if err != nil || !ok {
		return localModelInfo{}, ok, err
	}
	return localModelInfo{id: inst.ID, contextTokens: inst.ContextLength}, true, nil
}

func (b lmstudioBackend) MeasureSpeed(ctx context.Context, model string) (localSpeed, error) {
	speed, err := b.client.MeasureSpeed(ctx, model)
	if err != nil {
		return localSpeed{}, err
	}
	return localSpeed{tokensPerSecond: speed.TokensPerSecond, loadTime: speed.LoadTime}, nil
}

func (b lmstudioBackend) reloadsOnContextChange() bool { return false }

// fastModel is a local model that answers small side requests, with Claude as
// the backup.
type fastModel struct {
	localModel
	maxWait time.Duration
	url     *url.URL // local server's Anthropic-format endpoint
}

// localModel is a local model whose speed can be measured.
type localModel struct {
	name    string
	backend localBackend

	mu            sync.Mutex // guards the fields below
	speed         localSpeed
	contextTokens int
	retryAt       time.Time // when to measure again after a failure
}

// needsMeasuring reports whether the speed is unknown and it is time to try. Each
// try reloads the model, so one that fails isn't repeated right away.
func (l *localModel) needsMeasuring() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.speed.tokensPerSecond <= 0 && !time.Now().Before(l.retryAt)
}

const measureRetryDelay = 5 * time.Minute

// measure finds out how fast the model is on this device. Until it succeeds,
// the model isn't used.
func (l *localModel) measure(ctx context.Context) error {
	speed, err := l.backend.MeasureSpeed(ctx, l.name)
	var info localModelInfo
	if err == nil {
		info, err = l.backend.ContextLength(ctx, l.name)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		l.retryAt = time.Now().Add(measureRetryDelay)
		return err
	}
	l.speed = speed
	l.contextTokens = info.contextTokens
	return nil
}

// state returns what is known about the model right now and, if the backend
// tracks loaded copies, the instance ID that was checked.
func (l *localModel) state(ctx context.Context, busy bool) (m router.LocalModel, target string, err error) {
	l.mu.Lock()
	m = router.LocalModel{
		ContextTokens:   l.contextTokens,
		TokensPerSecond: l.speed.tokensPerSecond,
		LoadTime:        l.speed.loadTime,
		Busy:            busy,
	}
	l.mu.Unlock()

	info, loaded, err := l.backend.LoadedContextLength(ctx, l.name)
	if err != nil {
		return router.LocalModel{}, "", err
	}
	if loaded {
		target = info.id
		if info.contextTokens == m.ContextTokens {
			m.LoadTime = 0
		} else if !l.backend.reloadsOnContextChange() {
			// LM Studio keeps the loaded copy instead of reloading it for Orca.
			m.ContextTokens = info.contextTokens
			m.LoadTime = 0
		}
	}
	return m, target, nil
}

// localClient reports a redirect as a failure instead of following it, because the
// new address might not be on this device.
var localClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// localReply is a complete, checked reply that is ready to send to the app.
type localReply struct {
	contentType string
	body        []byte
}

// answer returns the model's reply to a request. An error means that Claude
// should answer instead, and says why.
func (f *fastModel) answer(ctx context.Context, req router.Request, body []byte, busy bool) (*localReply, error) {
	// The prediction can be wrong and a reply can ramble, so the limit also
	// applies to the complete answer.
	ctx, cancel := context.WithTimeout(ctx, f.maxWait)
	defer cancel()

	m, target, err := f.state(ctx, busy)
	if err != nil {
		return nil, err
	}
	if err := m.CheckFast(req, f.maxWait); err != nil {
		return nil, err
	}
	if target == "" {
		target = f.name
	}
	localBody, err := withModel(body, target)
	if err != nil {
		return nil, err
	}
	// This is a new request, so the app's credentials aren't passed on.
	localReq, err := http.NewRequestWithContext(ctx, http.MethodPost, f.url.String(), bytes.NewReader(localBody))
	if err != nil {
		return nil, err
	}
	localReq.Header.Set("Content-Type", "application/json")
	resp, err := localClient.Do(localReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	replyBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read local reply: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("local model returned %s", resp.Status)
	}

	reply := &localReply{contentType: resp.Header.Get("Content-Type"), body: replyBody}
	if err := reply.check(body); err != nil {
		return nil, fmt.Errorf("local reply is not usable: %w", err)
	}
	return reply, nil
}

// check returns an error if the reply is incomplete, or isn't in the format
// that the request asks for. Local runtimes can accept a request for a format
// without enforcing it.
func (lr *localReply) check(request []byte) error {
	parse := parseMessage
	if strings.HasPrefix(lr.contentType, "text/event-stream") {
		parse = parseStream
	}
	text, stopReason, err := parse(lr.body)
	if err != nil {
		return err
	}
	if stopReason != "end_turn" {
		return fmt.Errorf("it stopped early with reason %q", stopReason)
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("it is empty")
	}

	var req struct {
		OutputConfig struct {
			Format *struct {
				Schema struct {
					Required []string `json:"required"`
				} `json:"schema"`
			} `json:"format"`
		} `json:"output_config"`
	}
	if err := json.Unmarshal(request, &req); err != nil {
		return err
	}
	format := req.OutputConfig.Format
	if format == nil {
		return nil
	}
	// This catches the mistakes seen in practice, such as extra text around the
	// JSON. It doesn't check the type of each value.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &fields); err != nil {
		return fmt.Errorf("it is not a JSON object: %w", err)
	}
	for _, name := range format.Schema.Required {
		if _, ok := fields[name]; !ok {
			return fmt.Errorf("it has no %q field", name)
		}
	}
	return nil
}

// parseMessage returns the text of a complete reply in Anthropic's format.
func parseMessage(body []byte) (text, stopReason string, err error) {
	var message struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(body, &message); err != nil {
		return "", "", err
	}
	var b strings.Builder
	for _, block := range message.Content {
		b.WriteString(block.Text)
	}
	return b.String(), message.StopReason, nil
}

// parseStream returns the text of a streamed reply in Anthropic's format.
func parseStream(body []byte) (text, stopReason string, err error) {
	var b strings.Builder
	complete := false
	for line := range strings.Lines(string(body)) {
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		var event struct {
			Type  string `json:"type"`
			Delta struct {
				Text       string `json:"text"`
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return "", "", err
		}
		switch event.Type {
		case "content_block_delta":
			b.WriteString(event.Delta.Text)
		case "message_delta":
			stopReason = event.Delta.StopReason
		case "message_stop":
			complete = true
		}
	}
	if !complete {
		return "", "", errors.New("the stream ended early")
	}
	return b.String(), stopReason, nil
}
