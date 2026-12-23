package api

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/ausosagie/orca/internal/router"
)

// conversations remembers which model each conversation uses. It is safe for
// concurrent use, and its zero value is empty.
type conversations struct {
	mu     sync.Mutex
	models map[conversationKey]conversation
}

// conversationKey has the tier in it, so that planning and working can use different
// models in the same conversation.
type conversationKey struct {
	id   [sha256.Size]byte
	tier router.Tier
}

type conversation struct {
	model router.Model
	last  time.Time // when it was last used
}

const (
	maxConversations = 1000
	// conversationLife is longer than models keep what they read.
	conversationLife = time.Hour
)

func (c *conversations) get(key conversationKey) (m router.Model, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	found, ok := c.models[key]
	if !ok || time.Since(found.last) > conversationLife {
		return router.Model{}, false
	}
	found.last = time.Now()
	c.models[key] = found
	return found.model, true
}

func (c *conversations) set(key conversationKey, m router.Model) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.models) >= maxConversations {
		maps.DeleteFunc(c.models, func(_ conversationKey, v conversation) bool { return time.Since(v.last) > conversationLife })
	}
	if c.models == nil || len(c.models) >= maxConversations {
		c.models = make(map[conversationKey]conversation) // forgetting only costs time
	}
	c.models[key] = conversation{model: m, last: time.Now()}
}

// Claude Code's names for its session, and for an agent that it started there.
const (
	sessionHeader = "X-Claude-Code-Session-Id"
	agentHeader   = "X-Claude-Code-Agent-Id"
)

// hasTools reports whether a request offers tools to the model.
func hasTools(body []byte) bool {
	var request struct {
		Tools []json.RawMessage `json:"tools"`
	}
	return json.Unmarshal(body, &request) == nil && len(request.Tools) > 0
}

// conversationID identifies a request's conversation by Claude Code's own names for it,
// or else by what the user said before the model's first reply. ok is false if there
// is nothing to go by.
//
// continues is false if this must be a new conversation, even if an earlier one began
// with the same words, because there was no reply yet. Apps resend the whole
// conversation each time, but may change the instructions in it, so those don't
// count.
func conversationID(h http.Header, app string, body []byte) (id [sha256.Size]byte, continues, ok bool) {
	if session := h.Get(sessionHeader); session != "" {
		// Side requests are short, so the model that suits them may be too slow for the
		// conversation itself. Claude Code labels them only if it is told to, but they
		// also have no tools.
		class := h.Get(classHeader)
		isSide := class == sideClass || class == "" && !hasTools(body)
		return sha256.Sum256(fmt.Appendf(nil, "%q %q %q %t", app, session, h.Get(agentHeader), isSide)), true, true
	}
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
