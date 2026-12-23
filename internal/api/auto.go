package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/ausosagie/orca/internal/keys"
)

// serveAuto handles a request that leaves the choice of model to Orca. It picks
// the local batch model or the first OpenRouter model, and tries the other one if
// that fails before replying.
func (s *Server) serveAuto(w http.ResponseWriter, r *http.Request, req appRequest) {
	sendLocal := func(w http.ResponseWriter, r *http.Request) {
		s.sendToLocal(w, r, req)
	}
	if !req.app.AllowCloud || req.app.Name == "" || s.openRouterKey == "" || s.ledger == nil || len(s.openRouterModels) == 0 {
		sendLocal(w, r)
		return
	}
	model := s.openRouterModels[0]
	cloudReq := req
	var err error
	cloudReq.body, err = withModel(req.body, model)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	sendCloud := func(w http.ResponseWriter, r *http.Request) {
		s.sendToOpenRouter(w, r, cloudReq, model)
	}

	local, reason := s.checkAuto(r.Context(), req.app, req.body)
	s.logger.Info("Choosing a model", "app", req.app.Name, "local", local, "reason", reason)
	switch local {
	case localFirst:
		s.sendToEither(w, r, sendLocal, sendCloud)
	case localBackup:
		s.sendToEither(w, r, sendCloud, sendLocal)
	default:
		sendCloud(w, r)
	}
}

// localUse is how a request that may go to either model uses the local one.
type localUse string

const (
	localNever  localUse = "never"
	localBackup localUse = "backup"
	localFirst  localUse = "first"
)

// checkAuto decides how a request uses the local model, and says why.
func (s *Server) checkAuto(ctx context.Context, app keys.App, body []byte) (use localUse, reason string) {
	tokens := estimatedTokens(body)
	// The local backend answers this right away, unless something is wrong with it.
	stateCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	m, _, err := s.batch.state(stateCtx, s.localRequests.Load() > 0)
	if err != nil {
		return localNever, err.Error()
	}
	if m.TokensPerSecond <= 0 {
		s.measureBatch(ctx, false)
		return localBackup, "local model's speed is not known yet"
	}
	if m.LoadTimeUnknown {
		s.measureBatch(ctx, true) // which also loads it, or it would never be chosen again
	}
	if err := m.CheckFit(tokens); err != nil {
		return localNever, err.Error()
	}
	id, continues, ok := conversationID(app.Name, body)
	if continues {
		// Another model would have to read the whole conversation again.
		if earlier, found := s.conversations.get(id); found {
			return earlier, "conversation stays with its model"
		}
	}
	use, reason = localFirst, "local model can answer in time"
	if err := m.CheckWait(tokens, s.maxWait); err != nil {
		use, reason = localBackup, err.Error()
	}
	if ok {
		s.conversations.set(id, use)
	}
	return use, reason
}

// measureBatch times the batch model in the background, unless a local model is in
// use. It takes at most two minutes. It isn't done when Orca starts, because the
// model can take up a lot of memory. needLoadTime says whether the load time is needed
// too, and not only the speed.
func (s *Server) measureBatch(ctx context.Context, needLoadTime bool) {
	if !s.measuring.TryLock() {
		return
	}
	// Another request may have finished measuring since the caller checked.
	if !s.batch.needsMeasuring(needLoadTime) || !s.localRequests.CompareAndSwap(0, 1) {
		s.measuring.Unlock()
		return
	}
	go func() {
		defer s.measuring.Unlock()
		defer s.localRequests.Add(-1)
		// Later requests need the result too, so this outlives the request.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if err := s.batch.measure(ctx); err != nil {
			s.logger.Error("Could not measure the batch model, so orca/auto may use it only as a backup", "error", err)
		}
	}()
}

// sendToEither sends a request with first, and with second if first fails before
// the app has received anything.
func (s *Server) sendToEither(w http.ResponseWriter, r *http.Request, first, second http.HandlerFunc) {
	a := &attempt{w: w, header: make(http.Header)}
	func() {
		defer func() {
			// The proxy panics if it can't pass on a whole reply, but the app hasn't
			// seen any of a failed one.
			if p := recover(); p != nil && (p != http.ErrAbortHandler || !a.failed()) {
				panic(p)
			}
		}()
		first(a, r.Clone(r.Context())) // sending changes the headers
	}()
	if !a.failed() || r.Context().Err() != nil {
		return
	}
	s.logger.Warn("Model failed, so another one gets the request", "status", a.status)
	second(w, r)
}

// attempt is a ResponseWriter that passes on a reply only if it isn't an error.
type attempt struct {
	w      http.ResponseWriter
	header http.Header // used until the reply is passed on
	status int         // 0 until it is known
}

func (a *attempt) failed() bool { return a.status >= 400 }

// Header implements http.ResponseWriter.
func (a *attempt) Header() http.Header {
	if a.status != 0 && !a.failed() {
		return a.w.Header()
	}
	return a.header
}

// WriteHeader implements http.ResponseWriter.
func (a *attempt) WriteHeader(status int) {
	if status < 200 || a.status != 0 { // under 200, the real status is still to come
		return
	}
	a.status = status
	if !a.failed() {
		maps.Copy(a.w.Header(), a.header)
		a.w.WriteHeader(status)
	}
}

var errAttemptFailed = errors.New("the reply is an error, so the app doesn't get it")

// Write implements http.ResponseWriter. It returns an error if the reply isn't
// passed on, so that nobody waits for the rest of it.
func (a *attempt) Write(p []byte) (int, error) {
	a.WriteHeader(http.StatusOK) // does nothing if the status is known
	if a.failed() {
		return 0, errAttemptFailed
	}
	return a.w.Write(p)
}

// FlushError lets http.ResponseController send streamed replies on immediately.
func (a *attempt) FlushError() error {
	if a.status == 0 || a.failed() {
		return nil
	}
	return http.NewResponseController(a.w).Flush()
}

// conversations remembers how each conversation uses the local model. It is safe
// for concurrent use, and its zero value is empty.
type conversations struct {
	mu   sync.Mutex
	uses map[[sha256.Size]byte]conversation
}

type conversation struct {
	use  localUse
	last time.Time // when it was last used
}

const (
	maxConversations = 1000
	// conversationLife is longer than models keep what they read.
	conversationLife = time.Hour
)

func (c *conversations) get(id [sha256.Size]byte) (use localUse, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	found, ok := c.uses[id]
	if !ok || time.Since(found.last) > conversationLife {
		return "", false
	}
	found.last = time.Now()
	c.uses[id] = found
	return found.use, true
}

func (c *conversations) set(id [sha256.Size]byte, use localUse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.uses) >= maxConversations {
		maps.DeleteFunc(c.uses, func(_ [sha256.Size]byte, v conversation) bool { return time.Since(v.last) > conversationLife })
	}
	if c.uses == nil || len(c.uses) >= maxConversations {
		c.uses = make(map[[sha256.Size]byte]conversation) // forgetting only costs time
	}
	c.uses[id] = conversation{use: use, last: time.Now()}
}

// conversationID identifies a request's conversation by what the user said before
// the model's first reply. ok is false if there is nothing to go by. continues
// says whether there was a reply. If not, this is a new conversation, even if an
// earlier one began with the same words. Apps resend the whole conversation each
// time, but may change the instructions in it, so those don't count.
func conversationID(app string, body []byte) (id [sha256.Size]byte, continues, ok bool) {
	var request struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return id, false, false
	}
	hash := sha256.New()
	hash.Write([]byte(strconv.Quote(app))) // writing to a hash can't fail
	for _, message := range request.Messages {
		if message.Role == "assistant" {
			continues = ok
			break
		}
		if message.Role != "user" {
			continue
		}
		// Text can also be a list with one block. Apps use that to add markers for
		// caching, which they move as the conversation grows.
		if text, isText := message.Content.(string); isText {
			message.Content = []any{map[string]any{"type": "text", "text": text}}
		}
		if blocks, isList := message.Content.([]any); isList {
			for _, block := range blocks {
				if fields, isObject := block.(map[string]any); isObject {
					delete(fields, "cache_control")
				}
			}
		}
		content, err := json.Marshal(message.Content)
		if err != nil {
			return id, false, false
		}
		hash.Write(content)
		ok = true
	}
	return [sha256.Size]byte(hash.Sum(nil)), continues, ok
}
