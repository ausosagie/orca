package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/router"
)

// writeError sends an error in the format the app expects, which depends on the
// endpoint it called.
func writeError(w http.ResponseWriter, r *http.Request, status int, message string) {
	detail := map[string]string{"type": errorType(status), "message": message}
	reply := map[string]any{"error": detail}
	if strings.HasPrefix(r.URL.Path, "/v1/messages") {
		reply["type"] = "error" // Anthropic's format has this extra field
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Encoding strings can't fail. A write error means the app has gone, and
	// there is no one left to tell.
	_ = json.NewEncoder(w).Encode(reply)
}

// writeLocalOnlyError tells a local-only app that it can't use a cloud model.
func writeLocalOnlyError(w http.ResponseWriter, r *http.Request, app keys.App, model string) {
	writeError(w, r, http.StatusForbidden, fmt.Sprintf("app %q is local-only and %q is a cloud model, available: %s", app.Name, model, router.BatchModel))
}

// errorType returns the name both API formats use for a kind of failure.
func errorType(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	default:
		return "api_error"
	}
}
