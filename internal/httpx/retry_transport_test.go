package httpx

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

const testBody = `{"state":"success"}`

// step is the outcome of one attempt: a status, or an error when err is set.
type step struct {
	status     int
	retryAfter string
	err        error
}

// scriptedTransport plays steps in order and records the bodies it was sent.
type scriptedTransport struct {
	steps  []step
	bodies []string
}

func (s *scriptedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body := ""
	if req.Body != nil {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		_ = req.Body.Close()
		body = string(raw)
	}
	st := s.steps[len(s.bodies)]
	s.bodies = append(s.bodies, body)
	if st.err != nil {
		return nil, st.err
	}
	rec := httptest.NewRecorder()
	if st.retryAfter != "" {
		rec.Header().Set("Retry-After", st.retryAfter)
	}
	rec.WriteHeader(st.status)
	return rec.Result(), nil
}

func useFastPolicy(t *testing.T) {
	t.Helper()
	old := DefaultRetryPolicy()
	SetDefaultRetryPolicy(RetryPolicy{MaxAttempts: 3, InitialBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond})
	t.Cleanup(func() { SetDefaultRetryPolicy(old) })
}

func TestRetryTransport_WhatIsRetried(t *testing.T) {
	useFastPolicy(t)
	dialErr := &net.OpError{Op: "dial", Err: errors.New("connection refused")}

	tests := []struct {
		name       string
		method     string
		repeatable bool
		first      step
		wantCalls  int
	}{
		{"GET after EOF", http.MethodGet, false, step{err: io.EOF}, 2},
		{"DELETE after 502", http.MethodDelete, false, step{status: 502}, 2},
		{"marked POST after EOF", http.MethodPost, true, step{err: io.EOF}, 2},
		{"marked POST after 503", http.MethodPost, true, step{status: 503}, 2},
		{"marked POST after 408", http.MethodPost, true, step{status: 408}, 2},
		{"marked POST after 422", http.MethodPost, true, step{status: 422}, 1},
		{"marked POST after 403", http.MethodPost, true, step{status: 403}, 1},
		{"plain POST after EOF", http.MethodPost, false, step{err: io.EOF}, 1},
		{"plain POST after 502", http.MethodPost, false, step{status: 502}, 1},
		{"plain POST after 429", http.MethodPost, false, step{status: 429}, 2},
		{"plain POST never connected", http.MethodPost, false, step{err: dialErr}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.repeatable {
				ctx = WithRepeatable(ctx)
			}
			base := &scriptedTransport{steps: []step{tt.first, {status: http.StatusCreated}}}
			req, err := http.NewRequestWithContext(ctx, tt.method, "https://api.example.com/x", strings.NewReader(testBody))
			if err != nil {
				t.Fatal(err)
			}

			resp, err := (&RetryTransport{Base: base}).RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if got := len(base.bodies); got != tt.wantCalls {
				t.Fatalf("attempts = %d, want %d", got, tt.wantCalls)
			}
			for i, body := range base.bodies {
				if body != testBody {
					t.Errorf("attempt %d sent body %q, want %q", i+1, body, testBody)
				}
			}
			if tt.wantCalls == 2 && (err != nil || resp.StatusCode != http.StatusCreated) {
				t.Errorf("result = %v, %v, want 201", resp, err)
			}
		})
	}
}

func TestRetryTransport_ReturnsLastOutcomeWhenExhausted(t *testing.T) {
	useFastPolicy(t)

	base := &scriptedTransport{steps: []step{{err: io.EOF}, {err: io.EOF}, {status: http.StatusBadGateway}}}
	resp, err := (&RetryTransport{Base: base}).RoundTrip(newRequest(t, "https://api.example.com/x"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", resp.StatusCode)
	}

	base = &scriptedTransport{steps: []step{{status: 500}, {status: 500}, {err: io.EOF}}}
	resp, err = (&RetryTransport{Base: base}).RoundTrip(newRequest(t, "https://api.example.com/x"))
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, io.EOF) {
		t.Errorf("err = %v, want EOF", err)
	}
}

func TestRetryTransport_DoesNotWaitPastTheDeadline(t *testing.T) {
	old := DefaultRetryPolicy()
	SetDefaultRetryPolicy(RetryPolicy{})
	t.Cleanup(func() { SetDefaultRetryPolicy(old) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	base := &scriptedTransport{steps: []step{{status: http.StatusTooManyRequests, retryAfter: "20"}}}
	start := time.Now()
	resp, err := (&RetryTransport{Base: base}).RoundTrip(newRequest(t, "https://api.example.com/x").WithContext(ctx))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("status = %d, want the 429 itself", resp.StatusCode)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("returned after %v, want at once", elapsed)
	}
}

func TestRetryTransport_StopsWhenCanceled(t *testing.T) {
	old := DefaultRetryPolicy()
	SetDefaultRetryPolicy(RetryPolicy{InitialBackoff: 10 * time.Second})
	t.Cleanup(func() { SetDefaultRetryPolicy(old) })
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)

	base := &scriptedTransport{steps: []step{{err: io.EOF}}}
	resp, err := (&RetryTransport{Base: base}).RoundTrip(newRequest(t, "https://api.example.com/x").WithContext(ctx))
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestRetryTransport_CountsRetries(t *testing.T) {
	useFastPolicy(t)
	retries := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "test_transport_retries"}, []string{"host", "reason"})
	SetRetryMetrics(retries, nil)
	t.Cleanup(func() { SetRetryMetrics(nil, nil) })

	base := &scriptedTransport{steps: []step{{err: io.EOF}, {status: 200}}}
	resp, err := (&RetryTransport{Base: base}).RoundTrip(newRequest(t, "https://api.example.com/x"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_ = resp.Body.Close()
	if got := testutil.ToFloat64(retries.WithLabelValues("api.example.com", "network_error")); got != 1 {
		t.Errorf("retries = %v, want 1", got)
	}
}
