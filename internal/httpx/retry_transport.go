package httpx

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"go.uber.org/zap"
)

// drainLimit bounds how much of a discarded response is read so that its
// connection can be reused.
const drainLimit = 64 * 1024

type repeatableKey struct{}

// WithRepeatable marks the requests made with ctx as safe to send again even
// when the first one may have been processed (a dropped connection, a 5xx).
// Use it for a POST whose repetition does no harm. Requests with an idempotent
// method need no mark.
func WithRepeatable(ctx context.Context) context.Context {
	return context.WithValue(ctx, repeatableKey{}, true)
}

// RetryTransport is an http.RoundTripper that applies the process-wide
// RetryPolicy, for SDK clients that cannot go through DoWithRetryPolicy.
//
// A request that is repeatable (idempotent method, or WithRepeatable) is retried
// on network errors, 408, 429 and 5xx. Any other request is retried only when
// the server cannot have processed it: the connection was never established, or
// the answer was 429. When retries run out, the last response or error is
// returned unchanged, so callers see what they would have seen without retries.
type RetryTransport struct {
	Base http.RoundTripper
	Log  *zap.Logger // optional
}

// RoundTrip implements http.RoundTripper.
func (t *RetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	policy := DefaultRetryPolicy()
	ctx := req.Context()
	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil

	attemptReq := req
	for attempt := 1; ; attempt++ {
		resp, err := t.Base.RoundTrip(attemptReq)
		if err == nil && resp.StatusCode == http.StatusTooManyRequests {
			observeRateLimitHit(req.URL.Host)
		}
		if attempt >= policy.MaxAttempts || !replayable || ctx.Err() != nil || !shouldRetry(req, resp, err) {
			return resp, err
		}

		delay, ok := retryAfterDelay(resp, policy.MaxBackoff)
		if !ok {
			delay = backoffWithJitter(policy.InitialBackoff, policy.MaxBackoff, attempt-1)
		}
		// Waiting past the deadline would only replace this outcome with a
		// less useful "context deadline exceeded".
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
			return resp, err
		}

		next := req.Clone(ctx)
		if req.GetBody != nil {
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				return resp, err //nolint:nilerr // the outcome of the attempt matters more
			}
			next.Body = body
		}

		reason := retryReason(resp)
		observeRetry(req.URL.Host, reason)
		t.logRetry(req, resp, err, reason, attempt, delay)
		if resp != nil {
			_, _ = io.CopyN(io.Discard, resp.Body, drainLimit)
			_ = resp.Body.Close()
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			if next.Body != nil {
				_ = next.Body.Close()
			}
			return nil, ctx.Err()
		case <-timer.C:
		}
		attemptReq = next
	}
}

func (t *RetryTransport) logRetry(req *http.Request, resp *http.Response, err error, reason string, attempt int, delay time.Duration) {
	if t.Log == nil {
		return
	}
	fields := []zap.Field{
		zap.String("method", req.Method),
		zap.String("host", req.URL.Host),
		zap.String("path", req.URL.Path),
		zap.String("reason", reason),
		zap.Int("attempt", attempt),
		zap.Duration("delay", delay),
	}
	if resp != nil {
		fields = append(fields, zap.Int("status", resp.StatusCode))
	}
	if err != nil {
		fields = append(fields, zap.Error(err))
	}
	t.Log.Warn("request failed, retrying", fields...)
}

func shouldRetry(req *http.Request, resp *http.Response, err error) bool {
	if err != nil {
		return isRepeatable(req) || neverConnected(err)
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return true
	case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode >= 500:
		return isRepeatable(req)
	default:
		return false
	}
}

func isRepeatable(req *http.Request) bool {
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete:
		return true
	}
	marked, _ := req.Context().Value(repeatableKey{}).(bool)
	return marked
}

// neverConnected reports whether err happened while dialing, before any byte of
// the request was sent.
func neverConnected(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}
