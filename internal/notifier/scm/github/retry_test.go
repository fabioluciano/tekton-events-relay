package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"

	"github.com/fabioluciano/tekton-events-relay/internal/domain"
	"github.com/fabioluciano/tekton-events-relay/internal/notifier"
)

// dropFirst returns a server that cuts the connection of the first request
// after reading it, which the client sees as EOF, and answers 201 afterwards.
func dropFirst(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id": 1}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestHandlers_DroppedConnection(t *testing.T) {
	prNumber := 7
	event := domain.Event{
		Provider:  providerGitHub,
		Repo:      domain.Repo{Owner: "org", Name: "repo"},
		CommitSHA: "abc123",
		RunName:   "run-1",
		RunID:     "uid-1",
		Context:   "tekton/build",
		State:     domain.StateSuccess,
		PRNumber:  &prNumber,
	}

	tests := []struct {
		name      string
		build     func(c *Client) (notifier.ActionHandler, error)
		wantErr   bool
		wantCalls int32
	}{
		{
			name: "commit status is sent again",
			build: func(c *Client) (notifier.ActionHandler, error) {
				return NewStatusReporter(c, "default", zap.NewNop()), nil
			},
			wantCalls: 2,
		},
		{
			name: "check run is sent again",
			build: func(c *Client) (notifier.ActionHandler, error) {
				return NewCheckRunHandler(CheckRunConfig{Client: c}, zap.NewNop())
			},
			wantCalls: 2,
		},
		{
			// The first request may have created the comment.
			name: "comment is not sent again",
			build: func(c *Client) (notifier.ActionHandler, error) {
				return NewPRCommentHandler(PRCommentConfig{Client: c, Template: "{{.State}}"}, zap.NewNop())
			},
			wantErr:   true,
			wantCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, calls := dropFirst(t)
			h, err := tt.build(NewClient("token", srv.URL, false, zap.NewNop(), false))
			if err != nil {
				t.Fatal(err)
			}
			if err := h.Handle(context.Background(), event); (err != nil) != tt.wantErr {
				t.Errorf("Handle() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got := calls.Load(); got != tt.wantCalls {
				t.Errorf("requests = %d, want %d", got, tt.wantCalls)
			}
		})
	}
}
