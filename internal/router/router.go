// Package router picks the models that may answer a request, and puts them in the
// order in which to try them.
package router

import (
	"errors"
	"fmt"
	"time"
)

// LocalModel describes a local model's current state.
type LocalModel struct {
	ContextTokens   int           // or 0 if not known yet
	ContextUnknown  bool          // whether it isn't loaded, and may get another context than before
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

// CheckFit returns an error if a prompt is too long for m. If ContextUnknown is set,
// it returns nil, and the caller must check again once the model is loaded.
func (m LocalModel) CheckFit(tokens int) error {
	if m.ContextUnknown {
		return nil
	}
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
