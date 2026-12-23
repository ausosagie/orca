// Package router works out what kind of work a request is, and whether a local
// model can do it well enough and soon enough.
package router

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Role is the kind of work a request asks for.
type Role string

// The roles, from most to least demanding.
const (
	RolePlan    Role = "plan"    // deep reasoning, such as designing a change
	RoleExecute Role = "execute" // carrying out work, such as editing code
	RoleFast    Role = "fast"    // small side tasks, such as naming a session
	RoleBatch   Role = "batch"   // background work that can wait
)

// BatchModel is the model name apps use for background work.
const BatchModel = "orca/batch"

// AutoModel is the model name for requests that leave the choice to Orca.
const AutoModel = "orca/auto"

// Request describes a request without its content.
type Request struct {
	Model    string // the model the app asked for
	Class    string // Claude Code's label for the request, if it sent one
	TextOnly bool   // whether it has no tools, images or other extras
	Tokens   int    // estimated size
}

// Role returns the kind of work r asks for. Only Claude Code's own label marks a
// request as RoleFast. An app that asks for a small Claude model gets that
// model, not a local substitute.
func (r Request) Role() Role {
	switch {
	case r.Model == BatchModel:
		return RoleBatch
	case r.Class == "auxiliary":
		return RoleFast
	case strings.Contains(r.Model, "opus"), strings.Contains(r.Model, "fable"):
		return RolePlan
	default:
		return RoleExecute
	}
}

// LocalModel describes a local model's current state.
type LocalModel struct {
	ContextTokens   int
	TokensPerSecond float64       // prompt reading speed, or 0 if not measured yet
	LoadTime        time.Duration // time to load the model, or 0 if it is loaded
	LoadTimeUnknown bool          // whether it isn't loaded, and nobody knows how long that takes
	Busy            bool
}

// MaxPromptTokens returns the longest prompt m can take. It leaves a quarter of
// the context free for the reply.
func (m LocalModel) MaxPromptTokens() int {
	return m.ContextTokens * 3 / 4
}

// Wait predicts how long m takes to start replying to a prompt. It is only
// meaningful once TokensPerSecond has been measured, and if the load time is known.
func (m LocalModel) Wait(tokens int) time.Duration {
	return m.LoadTime + time.Duration(float64(tokens)/m.TokensPerSecond*float64(time.Second))
}

// CheckFast returns nil if m should answer a RoleFast request, or an error that
// says why not.
func (m LocalModel) CheckFast(r Request, maxWait time.Duration) error {
	if !r.TextOnly {
		return errors.New("request has tools, images or other extras")
	}
	return m.CheckWait(r.Tokens, maxWait)
}

// CheckFit returns an error if a prompt is too long for m.
func (m LocalModel) CheckFit(tokens int) error {
	if most := m.MaxPromptTokens(); tokens > most {
		return fmt.Errorf("prompt is too long: about %d tokens > %d maximum", tokens, most)
	}
	return nil
}

// CheckWait returns nil if m can start replying to a prompt within maxWait, or an
// error that says why not.
func (m LocalModel) CheckWait(tokens int, maxWait time.Duration) error {
	if m.TokensPerSecond <= 0 {
		return errors.New("local model's speed is not known yet")
	}
	if m.Busy {
		return errors.New("local model is busy")
	}
	if err := m.CheckFit(tokens); err != nil {
		return err
	}
	if m.LoadTimeUnknown {
		return errors.New("local model isn't loaded, and its load time is not known yet")
	}
	if wait := m.Wait(tokens); wait > maxWait {
		return fmt.Errorf("predicted wait of %s is over the limit of %s", wait.Round(100*time.Millisecond), maxWait)
	}
	return nil
}
