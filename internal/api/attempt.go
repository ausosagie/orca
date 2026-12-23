package api

import (
	"errors"
	"maps"
	"net/http"

	"github.com/ausosagie/orca/internal/router"
)

// try sends a request to one model, and returns the status of the reply, or 0 if there
// was none. The app gets the reply, unless it is an error and isLast is false.
func (s *Server) try(w http.ResponseWriter, r *http.Request, req poolRequest, m router.Model, isLast bool) (status int) {
	a := &attempt{w: w, header: make(http.Header), isLast: isLast}
	defer func() {
		status = a.status
		// The proxy panics if it can't pass on a whole reply, but the app hasn't seen
		// any of a dropped one.
		if p := recover(); p != nil && (p != http.ErrAbortHandler || !a.isDropped()) {
			panic(p)
		}
	}()
	req.send(a, r.Clone(r.Context()), m) // sending changes the headers
	return a.status
}

// attempt is a ResponseWriter that drops a reply if it is an error, so that another
// model can be tried.
type attempt struct {
	w      http.ResponseWriter
	isLast bool        // whether to pass on an error too
	header http.Header // used until the reply is passed on
	status int         // 0 until it is known
}

func (a *attempt) isDropped() bool { return a.status >= 400 && !a.isLast }

// Header implements http.ResponseWriter.
func (a *attempt) Header() http.Header {
	if a.status != 0 && !a.isDropped() {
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
	if !a.isDropped() {
		maps.Copy(a.w.Header(), a.header)
		a.w.WriteHeader(status)
	}
}

var errDropped = errors.New("the reply is an error, so the app doesn't get it")

// Write implements http.ResponseWriter. It returns an error if the reply isn't
// passed on, so that nobody waits for the rest of it.
func (a *attempt) Write(p []byte) (int, error) {
	a.WriteHeader(http.StatusOK) // does nothing if the status is known
	if a.isDropped() {
		return 0, errDropped
	}
	return a.w.Write(p)
}

// FlushError lets http.ResponseController send streamed replies on immediately.
func (a *attempt) FlushError() error {
	if a.status == 0 || a.isDropped() {
		return nil
	}
	return http.NewResponseController(a.w).Flush()
}
