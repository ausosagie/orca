package router

import (
	"testing"
	"time"
)

func TestRole(t *testing.T) {
	tests := []struct {
		req  Request
		want Role
	}{
		{req: Request{Model: "orca/batch"}, want: RoleBatch},
		{req: Request{Model: "claude-opus-5-6"}, want: RolePlan},
		{req: Request{Model: "claude-opus-5-6", Class: "main"}, want: RolePlan},
		{req: Request{Model: "claude-sonnet-5-6", Class: "main"}, want: RoleExecute},
		{req: Request{Model: "claude-sonnet-5-6", Class: "auxiliary"}, want: RoleFast},
		{req: Request{Model: "claude-opus-5-6", Class: "auxiliary"}, want: RoleFast},
		{req: Request{Model: "claude-haiku-5-5"}, want: RoleExecute},
		{req: Request{Model: "claude-something-new"}, want: RoleExecute},
	}
	for _, test := range tests {
		if got := test.req.Role(); got != test.want {
			t.Errorf("%+v.Role() = %q, want %q", test.req, got, test.want)
		}
	}
}

func TestCheckFast(t *testing.T) {
	const maxWait = 15 * time.Second
	ready := LocalModel{ContextTokens: 4000, TokensPerSecond: 100}

	tests := []struct {
		name    string
		model   LocalModel
		req     Request
		wantErr bool
	}{
		{name: "suitable", model: ready, req: Request{TextOnly: true, Tokens: 1000}},
		{name: "wait_at_limit", model: ready, req: Request{TextOnly: true, Tokens: 1500}},
		{name: "wait_over_limit", model: ready, req: Request{TextOnly: true, Tokens: 1501}, wantErr: true},
		{name: "not_text_only", model: ready, req: Request{Tokens: 1000}, wantErr: true},
		{name: "speed_unknown", model: LocalModel{ContextTokens: 4000}, req: Request{TextOnly: true, Tokens: 1000}, wantErr: true},
		{
			name:    "busy",
			model:   LocalModel{ContextTokens: 4000, TokensPerSecond: 100, Busy: true},
			req:     Request{TextOnly: true, Tokens: 1000},
			wantErr: true,
		},
		{
			name:    "slow_to_load",
			model:   LocalModel{ContextTokens: 4000, TokensPerSecond: 100, LoadTime: 6 * time.Second},
			req:     Request{TextOnly: true, Tokens: 1000},
			wantErr: true,
		},
		{
			name:    "load_time_unknown",
			model:   LocalModel{ContextTokens: 4000, TokensPerSecond: 100, LoadTimeUnknown: true},
			req:     Request{TextOnly: true, Tokens: 1000},
			wantErr: true,
		},
		{
			name:    "longer_than_context",
			model:   LocalModel{ContextTokens: 4000, TokensPerSecond: 10000},
			req:     Request{TextOnly: true, Tokens: 3001},
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.model.CheckFast(test.req, maxWait)
			if gotErr := err != nil; gotErr != test.wantErr {
				t.Errorf("%+v.CheckFast(%+v, %s) = %v, want error: %t", test.model, test.req, maxWait, err, test.wantErr)
			}
		})
	}
}
