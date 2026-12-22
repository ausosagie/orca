package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"net/http/httputil"

	"github.com/ausosagie/orca/internal/prices"
	"github.com/ausosagie/orca/internal/usage"
)

// bill works out what a request cost from what the provider reports about it.
type bill interface {
	// add takes in a usage report. A streamed reply can have several, and later
	// ones update earlier ones.
	add(report json.RawMessage) error
	// cost returns the cost in US dollars, and whether it is known.
	cost() (dollars float64, known bool)
	// isFree reports whether a request that fails with status costs nothing.
	isFree(status int) bool
}

// claudeBill is a bill from Anthropic, which reports tokens but not prices.
type claudeBill struct {
	model prices.Claude
	usage prices.ClaudeUsage
	known bool // whether the latest report has the output
}

func (b *claudeBill) add(report json.RawMessage) error {
	var output struct {
		OutputTokens *int `json:"output_tokens"`
	}
	if err := json.Unmarshal(report, &output); err != nil {
		return err
	}
	b.known = output.OutputTokens != nil
	return json.Unmarshal(report, &b.usage) // keeps the fields that report leaves out
}

func (b *claudeBill) isFree(status int) bool { return isFree(status) }

func (b *claudeBill) cost() (float64, bool) {
	return b.model.Cost(b.usage), b.known
}

// openRouterBill is a bill from OpenRouter, which reports the cost itself.
type openRouterBill struct {
	usage struct {
		Cost        *float64 `json:"cost"`
		OwnKey      bool     `json:"is_byok"`
		CostDetails struct {
			Upstream *float64 `json:"upstream_inference_cost"`
		} `json:"cost_details"`
	}
}

func (b *openRouterBill) add(report json.RawMessage) error {
	return json.Unmarshal(report, &b.usage)
}

func (b *openRouterBill) isFree(status int) bool { return isFree(status) }

func (b *openRouterBill) cost() (float64, bool) {
	if b.usage.Cost == nil {
		return 0, false
	}
	dollars := *b.usage.Cost
	if b.usage.OwnKey {
		// The model's provider charges the user separately in this case.
		if b.usage.CostDetails.Upstream == nil {
			return 0, false
		}
		dollars += *b.usage.CostDetails.Upstream
	}
	return dollars, dollars >= 0 && !math.IsInf(dollars, 0)
}

// meter reads a provider's reply on its way to the app, to find out how many
// tokens the request used and what it cost. Set done before use, and bill if
// Orca pays.
type meter struct {
	bill bill
	// done is called when the reply has ended, but before the app gets the last
	// part. The app's next request then sees the real cost. It isn't called if
	// the end can't be recognized in time.
	done func()

	body     io.ReadCloser
	status   int // 0 if there was no reply
	stream   bool
	left     int64  // bytes of the reply still to come, or negative if unknown
	unread   []byte // the unfinished line of a stream, or a whole reply
	stopped  bool   // whether a stream in Gemini's format said that the model is done
	finished bool   // whether the end of a stream was seen, or a whole reply was read
	reported bool   // whether the final usage was reported
	tooLong  bool   // whether unread passed maxUnread, so m stopped reading
	err      error  // the first problem that makes the usage unclear

	report    tokenReport
	reportErr error // the first problem that makes only the tokens unclear
}

// maxUnread limits the memory that one reply can take up. Real replies are far
// shorter.
const maxUnread = 16 << 20

// attach returns a copy of proxy whose replies m reads.
func (m *meter) attach(proxy *httputil.ReverseProxy) *httputil.ReverseProxy {
	metered := *proxy
	metered.ModifyResponse = func(resp *http.Response) error {
		if err := proxy.ModifyResponse(resp); err != nil {
			return err
		}
		m.watch(resp)
		return nil
	}
	return &metered
}

// watch makes m read resp as the app receives it.
func (m *meter) watch(resp *http.Response) {
	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	m.stream = err == nil && kind == "text/event-stream"
	m.status = resp.StatusCode
	m.left = resp.ContentLength
	m.body = resp.Body
	resp.Body = m
}

// Read implements io.Reader.
func (m *meter) Read(p []byte) (int, error) {
	n, err := m.body.Read(p)
	if !m.tooLong {
		m.unread = append(m.unread, p[:n]...)
	}
	if m.stream {
		for {
			line, rest, ok := bytes.Cut(m.unread, []byte("\n"))
			if !ok {
				break
			}
			m.readLine(line)
			m.unread = rest
		}
	}
	if len(m.unread) > maxUnread {
		m.tooLong = true
		m.unread = nil
		m.fail(errors.New("the reply is too long to read"))
	}
	if m.left > 0 {
		m.left -= int64(n)
	}
	if m.finished || m.left == 0 {
		m.done()
	}
	return n, err
}

// Close implements io.Closer.
func (m *meter) Close() error {
	return m.body.Close()
}

// readLine reads one line of a stream.
func (m *meter) readLine(line []byte) {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return // an event name, a comment or an empty line
	}
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("[DONE]")) { // ends a stream in OpenAI's format
		m.finished = true
		return
	}
	m.readObject(data)
}

// readObject reads a whole reply, or one event of a stream.
func (m *meter) readObject(data []byte) {
	var object struct {
		Type    string          `json:"type"`
		Usage   json.RawMessage `json:"usage"`
		Error   any             `json:"error"`
		Message struct {
			Usage json.RawMessage `json:"usage"`
		} `json:"message"`

		// Gemini's format.
		UsageMetadata json.RawMessage `json:"usageMetadata"`
		Candidates    []struct {
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		PromptFeedback struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
	}
	if err := json.Unmarshal(data, &object); err != nil {
		m.fail(err)
		return
	}
	if object.Error != nil {
		m.fail(errors.New("the reply ended in an error"))
	}
	// A stream in Anthropic's format starts with a message that reports the input,
	// and gives the final usage in a later event.
	for _, report := range []json.RawMessage{object.Message.Usage, object.Usage, object.UsageMetadata} {
		if isMissing(report) {
			continue
		}
		if m.bill != nil {
			if err := m.bill.add(report); err != nil {
				m.fail(err)
			}
		}
		// Like a bill, this keeps the fields that a later report leaves out.
		if err := json.Unmarshal(report, &m.report); err != nil && m.reportErr == nil {
			m.reportErr = err
		}
	}
	m.reported = m.reported || !isMissing(object.Usage) || !isMissing(object.UsageMetadata)
	if object.Type == "message_stop" { // ends a stream in Anthropic's format
		m.finished = true
	}
	// A stream in Gemini's format has no event for its end. Every event can report
	// the usage so far, which is final once the model has stopped.
	m.stopped = m.stopped || object.PromptFeedback.BlockReason != ""
	for _, candidate := range object.Candidates {
		m.stopped = m.stopped || candidate.FinishReason != ""
	}
	if m.stopped && !isMissing(object.UsageMetadata) {
		m.finished = true
	}
}

func (m *meter) fail(err error) {
	if m.err == nil {
		m.err = err
	}
}

// cost returns what the request cost in US dollars, and whether that is known.
// Call it once the reply has been read.
func (m *meter) cost() (dollars float64, known bool) {
	if m.bill.isFree(m.status) {
		return 0, true
	}
	if !m.complete() {
		return 0, false
	}
	return m.bill.cost()
}

// tokens returns how many tokens the request used, and whether that is known.
// Call it once the reply has been read.
func (m *meter) tokens() (count usage.Tokens, known bool) {
	if !m.complete() || m.reportErr != nil {
		return usage.Tokens{}, false
	}
	count = m.report.total()
	return count, count.Input >= 0 && count.Cached >= 0 && count.Output >= 0
}

// complete reports whether the whole reply arrived with its usage in it.
func (m *meter) complete() bool {
	if m.status != http.StatusOK {
		return false
	}
	if !m.stream && !m.finished {
		m.finished = true
		m.readObject(m.unread) // fails if the reply was cut off
		m.unread = nil
	}
	return m.finished && m.reported && m.err == nil
}

// isFree reports whether a request that fails with status costs nothing at
// Anthropic and OpenRouter. For errors at a model's provider, OpenRouter promises that on
// https://openrouter.ai/docs/guides/features/zero-completion-insurance. After a
// timeout, the model may have kept working.
func isFree(status int) bool {
	switch status {
	case http.StatusRequestTimeout:
		return false
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, 529: // 529 means overloaded
		return true
	}
	return status >= 400 && status < 500
}
