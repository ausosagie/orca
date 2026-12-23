package prices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"
)

// maxAge is how long OpenRouter's prices are used before asking again.
const maxAge = time.Hour

// A lookup that took slowLookup or longer and failed isn't repeated for retryDelay.
// Without this, a request that tries several models could wait for the same failure
// once for each. A quick failure costs little to repeat, and may be over already.
const (
	slowLookup = time.Second
	retryDelay = 5 * time.Second
)

// OpenRouter looks up the prices that OpenRouter publishes. It is safe for
// concurrent use.
type OpenRouter struct {
	url    string
	client *http.Client
	now    func() time.Time

	mu     sync.Mutex // guards the fields below
	latest *lookup    // the last one that worked, or nil
	next   *lookup    // the one that is running, or nil
	failed *lookup    // the last one, if it was slow and failed, or nil
}

// lookup is one request for the list of models. Everyone who needs the list
// waits for the same one.
type lookup struct {
	done chan struct{} // closed once the fields below are set

	models  map[string]openRouterModel
	fetched time.Time
	err     error
}

// NewOpenRouter returns an OpenRouter that asks the API at address.
func NewOpenRouter(address *url.URL) *OpenRouter {
	return &OpenRouter{
		url:    address.JoinPath("/v1/models").String(),
		client: &http.Client{Timeout: 15 * time.Second},
		now:    time.Now,
	}
}

type openRouterModel struct {
	ID            string `json:"id"`
	ContextLength int    `json:"context_length"`
	Architecture  struct {
		OutputModalities []string `json:"output_modalities"`
	} `json:"architecture"`
	Pricing struct {
		openRouterPrices
		// Overrides replace the prices for long prompts or at certain times.
		Overrides []openRouterPrices `json:"overrides"`
	} `json:"pricing"`
	// TopProvider can offer less than the model supports.
	TopProvider struct {
		Context   int `json:"context_length"`        // 0 if unknown
		MaxOutput int `json:"max_completion_tokens"` // 0 if there is no limit
	} `json:"top_provider"`
}

// openRouterPrices are in dollars for each token, or for each request. A missing
// price is "".
type openRouterPrices struct {
	Prompt       string `json:"prompt"`
	Completion   string `json:"completion"`
	CacheWrite   string `json:"input_cache_write"`
	CacheWrite1h string `json:"input_cache_write_1h"`
	Image        string `json:"image"`
	ImageToken   string `json:"image_token"`
	Reasoning    string `json:"internal_reasoning"`
	Request      string `json:"request"`
}

// ErrLookup means that OpenRouter's list of prices couldn't be read, which says
// nothing about the model.
var ErrLookup = errors.New("look up OpenRouter's prices")

// Rates returns the highest prices that can apply to a model. It returns an error
// if they are unknown, or if the model can reply with more than text. The error is
// ErrLookup if that isn't known either.
func (o *OpenRouter) Rates(ctx context.Context, model string) (Rates, error) {
	models, err := o.list(ctx)
	if err != nil {
		return Rates{}, fmt.Errorf("%w: %w", ErrLookup, err)
	}
	m, ok := models[model]
	if !ok {
		return Rates{}, fmt.Errorf("OpenRouter lists no price for %q", model)
	}
	return m.rates()
}

// list returns the models that OpenRouter offers. It asks again if the last
// answer is too old.
func (o *OpenRouter) list(ctx context.Context) (map[string]openRouterModel, error) {
	o.mu.Lock()
	if o.latest != nil && o.now().Sub(o.latest.fetched) <= maxAge {
		defer o.mu.Unlock()
		return o.latest.models, nil
	}
	if o.failed != nil && o.now().Sub(o.failed.fetched) <= retryDelay {
		defer o.mu.Unlock()
		return nil, o.failed.err
	}
	l := o.next
	if l == nil {
		l = &lookup{done: make(chan struct{})}
		o.next = l
		// Others may be waiting too, so this goes on if ctx is cancelled. It ends
		// when the client's time limit is over at the latest.
		go o.run(context.WithoutCancel(ctx), l)
	}
	o.mu.Unlock()

	select {
	case <-l.done:
		return l.models, l.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// run does a lookup and shares the result.
func (o *OpenRouter) run(ctx context.Context, l *lookup) {
	start := time.Now()
	l.models, l.err = o.fetch(ctx)
	isSlow := time.Since(start) >= slowLookup
	l.fetched = o.now()
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failed = nil
	switch {
	case l.err == nil:
		o.latest = l
	case isSlow:
		o.failed = l
	}
	o.next = nil
	close(l.done)
}

// fetch asks OpenRouter for its models.
func (o *OpenRouter) fetch(ctx context.Context) (map[string]openRouterModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := o.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %s", resp.Status)
	}
	var list struct {
		Data []openRouterModel `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, err
	}
	if len(list.Data) == 0 {
		return nil, errors.New("the list of models is empty")
	}
	models := make(map[string]openRouterModel, len(list.Data))
	for _, m := range list.Data {
		models[m.ID] = m
	}
	return models, nil
}

func (m openRouterModel) rates() (Rates, error) {
	if !slices.Equal(m.Architecture.OutputModalities, []string{"text"}) {
		return Rates{}, fmt.Errorf("%q can reply with more than text, which Orca can't price yet", m.ID)
	}
	if m.Pricing.Prompt == "" || m.Pricing.Completion == "" {
		return Rates{}, fmt.Errorf("OpenRouter lists no price for %q", m.ID)
	}
	r := Rates{MaxOutput: m.TopProvider.MaxOutput, Context: m.ContextLength}
	if limit := m.TopProvider.Context; limit > 0 {
		r.Context = min(r.Context, limit)
	}
	if r.MaxOutput <= 0 {
		r.MaxOutput = r.Context
	}
	if r.MaxOutput <= 0 {
		return Rates{}, fmt.Errorf("OpenRouter lists no output limit for %q", m.ID)
	}
	for _, p := range append([]openRouterPrices{m.Pricing.openRouterPrices}, m.Pricing.Overrides...) {
		for _, price := range []struct {
			text    string
			highest *float64
		}{
			{text: p.Prompt, highest: &r.Prompt},
			{text: p.Prompt, highest: &r.Input},
			{text: p.CacheWrite, highest: &r.Input},
			{text: p.CacheWrite1h, highest: &r.Input},
			{text: p.Image, highest: &r.Input},
			{text: p.ImageToken, highest: &r.Input},
			{text: p.Completion, highest: &r.Output},
			{text: p.Reasoning, highest: &r.Output},
			{text: p.Request, highest: &r.Request},
		} {
			if price.text == "" {
				continue
			}
			dollars, err := strconv.ParseFloat(price.text, 64)
			// Models that pick another model have a price of -1.
			if err != nil || !(dollars >= 0) {
				return Rates{}, fmt.Errorf("OpenRouter's price for %q is %q, which is not an amount", m.ID, price.text)
			}
			*price.highest = max(*price.highest, dollars)
		}
	}
	// Storing input for an hour costs more than the usual few minutes. Claude's
	// price for that is twice the input price, so allow for it if none is listed.
	if m.Pricing.CacheWrite != "" && m.Pricing.CacheWrite1h == "" {
		r.Input = max(r.Input, 2*r.Prompt)
	}
	return r, nil
}
