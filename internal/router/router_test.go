package router

import (
	"testing"
	"time"
)

func TestCheckWait(t *testing.T) {
	const maxWait = 15 * time.Second
	ready := LocalModel{ContextTokens: 4000, TokensPerSecond: 100}

	tests := []struct {
		name    string
		model   LocalModel
		tokens  int
		wantErr bool
	}{
		{name: "suitable", model: ready, tokens: 1000},
		{name: "wait_at_limit", model: ready, tokens: 1500},
		{name: "wait_over_limit", model: ready, tokens: 1501, wantErr: true},
		{name: "speed_unknown", model: LocalModel{ContextTokens: 4000}, tokens: 1000, wantErr: true},
		{name: "busy", model: LocalModel{ContextTokens: 4000, TokensPerSecond: 100, Busy: true}, tokens: 1000, wantErr: true},
		{name: "slow_to_load", model: LocalModel{ContextTokens: 4000, TokensPerSecond: 100, LoadTime: 6 * time.Second}, tokens: 1000, wantErr: true},
		{name: "load_time_unknown", model: LocalModel{ContextTokens: 4000, TokensPerSecond: 100, LoadTimeUnknown: true}, tokens: 1000, wantErr: true},
		{name: "context_unknown", model: LocalModel{ContextTokens: 100, ContextUnknown: true, TokensPerSecond: 10000}, tokens: 1000},
		{name: "longer_than_context", model: LocalModel{ContextTokens: 4000, TokensPerSecond: 10000}, tokens: 3001, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.model.CheckWait(test.tokens, maxWait)
			if gotErr := err != nil; gotErr != test.wantErr {
				t.Errorf("%+v.CheckWait(%d, %s) = %v, want error: %t", test.model, test.tokens, maxWait, err, test.wantErr)
			}
		})
	}
}
