package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/prices"
)

// servePlan handles a request for a plan that leaves the choice of model to Orca.
// The plan model gets it. If that fails before replying, the request goes where it
// would without a plan model. Use canPlan first.
func (s *Server) servePlan(w http.ResponseWriter, r *http.Request, req geminiRequest) {
	s.logger.Info("Choosing a model", "app", req.app.Name, "plan_model", s.planModel, "reason", "the app is planning")
	if _, ok := prices.GeminiModel(s.planModel); !ok {
		s.serveTranslated(w, r, req, s.planWithOpenRouter)
		return
	}
	s.sendToEither(w, r, func(w http.ResponseWriter, r *http.Request) {
		s.sendToGemini(w, r, req, s.planModel)
	}, func(w http.ResponseWriter, r *http.Request) {
		s.serveTranslated(w, r, req, s.serveAuto)
	})
}

// planWithOpenRouter is servePlan for a plan model that needs a translation.
func (s *Server) planWithOpenRouter(w http.ResponseWriter, r *http.Request, req appRequest) {
	planReq := req
	var err error
	planReq.body, err = withModel(req.body, s.planModel)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	s.sendToEither(w, r, func(w http.ResponseWriter, r *http.Request) {
		s.sendToOpenRouter(w, r, planReq, s.planModel)
	}, func(w http.ResponseWriter, r *http.Request) {
		if s.planModel == s.openRouterModels[0] {
			s.sendToOllama(w, r, req) // serveAuto could try the plan model again
			return
		}
		s.serveAuto(w, r, req)
	})
}

// canPlan reports whether app may use the plan model, and Orca can pay for it.
func (s *Server) canPlan(app keys.App) bool {
	if s.planModel == "" || !app.AllowCloud || app.Name == "" || s.ledger == nil {
		return false
	}
	if _, ok := prices.GeminiModel(s.planModel); ok {
		return s.geminiKey != ""
	}
	return s.openRouterKey != "" && slices.Contains(s.openRouterModels, s.planModel)
}

// isPlanning reports whether a request in Gemini's format is part of making a plan,
// going by how the Antigravity CLI writes down what its user typed. In plan mode,
// that starts with "/plan".
//
// Only the user may ask for a plan, because the plan model can cost money. Text from
// files and tools arrives in other places. Agents that a script started are the
// exception: their prompts look like the user's, but they have a tool to hand in
// their result.
func isPlanning(body []byte) bool {
	var request struct {
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"contents"`
		Tools []struct {
			Functions []struct {
				Name string `json:"name"`
			} `json:"functionDeclarations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return false // whoever handles the request says what is wrong with it
	}
	for _, tool := range request.Tools {
		for _, function := range tool.Functions {
			if function.Name == "finish" {
				return false
			}
		}
	}
	for _, content := range slices.Backward(request.Contents) {
		if content.Role == "model" {
			continue
		}
		for _, part := range slices.Backward(content.Parts) {
			text, ok := strings.CutPrefix(part.Text, "<USER_REQUEST>")
			if !ok {
				continue // such as a message from the app itself
			}
			text, _, _ = strings.Cut(text, "</USER_REQUEST>")
			text = strings.TrimSpace(text)
			if asksForChanges(text) {
				continue // to a plan, if the message before this one asked for one
			}
			return startsWithPlan(text)
		}
	}
	return false
}

// asksForChanges reports whether text is the Antigravity CLI's note that the user
// rejected a document, as in "[Rejected] plan.md", or commented on it, as in
// "[plan.md]" with the comments on the next lines. Approving one is different,
// because then the work starts.
func asksForChanges(text string) bool {
	line, _, _ := strings.Cut(text, "\n")
	line = strings.TrimSpace(line)
	return strings.HasPrefix(line, "[Rejected] ") || strings.HasPrefix(line, "[") && strings.HasSuffix(line, ".md]")
}

// startsWithPlan reports whether "/plan" is one of the commands at the start of
// text. There can be several, as in "/plan /grill-me Add a cache".
func startsWithPlan(text string) bool {
	for word := range strings.FieldsSeq(text) {
		if word == "/plan" {
			return true
		}
		if !strings.HasPrefix(word, "/") {
			return false
		}
	}
	return false
}
