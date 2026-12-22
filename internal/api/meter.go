package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"

	"github.com/ausosagie/orca/internal/prices"
)

// bill works out what a request cost from what the provider reports about it.
type bill interface {
	// add takes in a usage report. A streamed reply can have several, and later
	// ones update earlier ones.
	add(usage json.RawMessage) error
	// cost returns the cost in US dollars, and whether it is known.
	cost() (dollars float64, known bool)
}

// claudeBill is a bill from Anthropic, which reports tokens but not prices.
type claudeBill struct {
	model prices.Claude
	usage prices.ClaudeUsage
	known bool // whether the latest report has the output
}

func (b *claudeBill) add(usage json.RawMessage) error {
	var report struct {
		OutputTokens *int `json:"output_tokens"`
	}
	if err := json.Unmarshal(usage, &report); err != nil {
		return err
	}
	b.known = report.OutputTokens != nil
	return json.Unmarshal(usage, &b.usage) // keeps the fields that usage leaves out
}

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

func (b *openRouterBill) add(usage json.RawMessage) error {
	return json.Unmarshal(usage, &b.usage)
}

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

// meter reads a provider's reply on its way to the app, to find out what the
// request cost. Set the first two fields before use.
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
	finished bool   // whether the end of a stream was seen
	reported bool   // whether the final usage was reported
	err      error  // the first problem that makes the cost unclear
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
	m.unread = append(m.unread, p[:n]...)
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
	for _, usage := range []json.RawMessage{object.Message.Usage, object.Usage} {
		if isMissing(usage) {
			continue
		}
		if err := m.bill.add(usage); err != nil {
			m.fail(err)
		}
	}
	m.reported = m.reported || !isMissing(object.Usage)
	if object.Type == "message_stop" { // ends a stream in Anthropic's format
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
	if isFree(m.status) {
		return 0, true
	}
	if m.status != http.StatusOK {
		return 0, false
	}
	if !m.stream {
		m.readObject(m.unread)
		m.unread = nil
	} else if !m.finished {
		return 0, false
	}
	if m.err != nil || !m.reported {
		return 0, false
	}
	return m.bill.cost()
}

// isFree reports whether a request that fails with status costs nothing. For
// errors at a model's provider, OpenRouter promises that on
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
