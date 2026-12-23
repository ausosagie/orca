package usage

import (
	"path/filepath"
	"time"
)

// Choice describes how Orca picked a model for one request. It has no text from
// the request in it.
type Choice struct {
	Time      time.Time `json:"time"`
	App       string    `json:"app,omitempty"` // empty if the app has no Orca key
	Requested string    `json:"requested"`     // the model that the app asked for
	Tier      string    `json:"tier"`          // the lowest that could answer
	Strategy  string    `json:"strategy"`
	Tokens    int       `json:"tokens"` // estimated size of the prompt
	Reason    string    `json:"reason"` // why the first model came first, or why there was none
	// Models are all models in the pool: first the ones that could answer, in the
	// order in which Orca would try them, then the others.
	Models []Considered `json:"models"`
}

// Considered is what became of one model in a Choice.
type Considered struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Tier     string `json:"tier"`
	Answered bool   `json:"answered,omitempty"`
	Result   string `json:"result"` // such as "answered" or "below the tier"
}

// AddChoice saves a choice.
func (l *Log) AddChoice(c Choice) error {
	c.Time = c.Time.UTC()
	c.Requested = shorten(c.Requested)
	return l.add(choicesPath(l.dir, c.Time.Format(MonthFormat)), c)
}

// ReadChoices returns the choices of a month, oldest first. Like Read, it leaves out
// lines that it can't read, and returns how many there are.
func ReadChoices(dir, month string) (choices []Choice, unreadable int, err error) {
	return read[Choice](dir, month, choicesPath)
}

func choicesPath(dir, month string) string {
	return filepath.Join(dir, month+".choices.jsonl")
}
