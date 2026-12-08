package pipeops

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type seenRequest struct {
	body string
	key  string
}

// retryServer records every request that reaches it and answers with
// respond. respond may drop the connection by hijacking it.
func retryServer(t *testing.T, respond func(w http.ResponseWriter, attempt int)) (*httptest.Server, func() []seenRequest) {
	t.Helper()
	var mu sync.Mutex
	var seen []seenRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		mu.Lock()
		seen = append(seen, seenRequest{body: string(b), key: r.Header.Get(IdempotencyKeyHeader)})
		n := len(seen)
		mu.Unlock()
		respond(w, n)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []seenRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]seenRequest(nil), seen...)
	}
}

// dropConnection simulates a server that ran the request and then lost the
// connection before the response reached the client.
func dropConnection(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		panic("hijacking not supported")
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		panic(err)
	}
	if err := conn.Close(); err != nil {
		panic(err)
	}
}

func fastRetryClient(t *testing.T, url string) *Client {
	t.Helper()
	c, err := NewClient(url, WithRetryConfig(&RetryConfig{
		MaxRetries:   3,
		RetryWaitMin: time.Millisecond,
		RetryWaitMax: 2 * time.Millisecond,
		RetryPolicy:  defaultRetryPolicy,
		InFlightWait: 2 * time.Second,
	}))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func postDeploy(t *testing.T, c *Client, ctx context.Context) error {
	t.Helper()
	req, err := c.NewRequest(http.MethodPost, "project/redeploy/p1", map[string]string{"branch": "main"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Do(ctx, req, nil)
	return err
}

func TestWriteWithoutKeyIsNotRepeatedAfterADroppedResponse(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, _ int) { dropConnection(w) })
	if err := postDeploy(t, fastRetryClient(t, srv.URL), context.Background()); err == nil {
		t.Fatal("want an error for a dropped response")
	}
	if got := len(seen()); got != 1 {
		t.Fatalf("server ran the write %d times, want 1", got)
	}
}

func TestWriteWithoutKeyIsNotRepeatedAfter5xx(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusServiceUnavailable) })
	if err := postDeploy(t, fastRetryClient(t, srv.URL), context.Background()); err == nil {
		t.Fatal("want an error for a 503")
	}
	if got := len(seen()); got != 1 {
		t.Fatalf("server ran the write %d times, want 1", got)
	}
}

func TestWriteWithoutKeyIsRetriedOn429(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, n int) {
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	if err := postDeploy(t, fastRetryClient(t, srv.URL), context.Background()); err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	got := seen()
	if len(got) != 2 || got[1].body != got[0].body || got[1].body == "" {
		t.Fatalf("want 2 attempts with the same non-empty body, got %+v", got)
	}
}

func TestWriteWithKeyIsRetriedWithItsBodyAndKey(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, n int) {
		if n < 3 {
			dropConnection(w)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	ctx := WithIdempotencyKey(context.Background(), "deploy-p1-abc")
	if err := postDeploy(t, fastRetryClient(t, srv.URL), ctx); err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	got := seen()
	if len(got) != 3 {
		t.Fatalf("attempts = %d, want 3", len(got))
	}
	for i, r := range got {
		if r.body != got[0].body || r.body == "" {
			t.Errorf("attempt %d body = %q, want %q", i+1, r.body, got[0].body)
		}
		if r.key != "deploy-p1-abc" {
			t.Errorf("attempt %d key = %q", i+1, r.key)
		}
	}
}

func TestGetIsStillRetriedOn5xx(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, n int) {
		if n < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	c := fastRetryClient(t, srv.URL)
	req, err := c.NewRequest(http.MethodGet, "project/p1", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithIdempotencyKey(context.Background(), "ignored-on-get")
	if _, err := c.Do(ctx, req, nil); err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	got := seen()
	if len(got) != 3 {
		t.Fatalf("attempts = %d, want 3", len(got))
	}
	if got[0].key != "" {
		t.Errorf("a GET was sent an idempotency key: %q", got[0].key)
	}
}

func TestWriteIsRetriedWhenTheConnectionCannotOpen(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // nothing listens: every dial fails
	var mu sync.Mutex
	attempts := 0
	c := fastRetryClient(t, url)
	c.client.Transport = roundTripCounter{next: http.DefaultTransport, count: func() { mu.Lock(); attempts++; mu.Unlock() }}
	if err := postDeploy(t, c, context.Background()); err == nil {
		t.Fatal("want an error")
	}
	if attempts != 4 {
		t.Fatalf("attempts = %d, want 4 (a write that never left is safe to retry)", attempts)
	}
}

type roundTripCounter struct {
	next  http.RoundTripper
	count func()
}

func (r roundTripCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	r.count()
	return r.next.RoundTrip(req)
}

func TestCallerSetKeyIsKept(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusOK) })
	c := fastRetryClient(t, srv.URL)
	req, err := c.NewRequest(http.MethodPost, "project/redeploy/p1", map[string]string{"branch": "main"})
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(IdempotencyKeyHeader, "caller-key")
	if _, err := c.Do(WithIdempotencyKey(context.Background(), "context-key"), req, nil); err != nil {
		t.Fatal(err)
	}
	if got := seen(); len(got) != 1 || got[0].key != "caller-key" {
		t.Fatalf("want the caller's key to win, got %+v", got)
	}
}

func TestKeyedWriteWaitsWhileTheSameKeyIsStillRunning(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, n int) {
		if n == 1 {
			w.Header().Set("X-Idempotency-Status", "processing")
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.Header().Set("X-Idempotency-Status", "cached")
		w.WriteHeader(http.StatusOK)
	})
	ctx := WithIdempotencyKey(context.Background(), "k1")
	if err := postDeploy(t, fastRetryClient(t, srv.URL), ctx); err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if got := seen(); len(got) != 2 || got[1].key != "k1" {
		t.Fatalf("want a second ask with the same key, got %+v", got)
	}
}

func TestUnkeyedConflictIsNotRetried(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, _ int) {
		w.Header().Set("X-Idempotency-Status", "processing")
		w.WriteHeader(http.StatusConflict)
	})
	if err := postDeploy(t, fastRetryClient(t, srv.URL), context.Background()); err == nil {
		t.Fatal("want an error")
	}
	if got := len(seen()); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
}

func TestLastAttemptKeepsTheAPIErrorMessage(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, _ int) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		if _, err := w.Write([]byte(`{"message":"cluster is unreachable"}`)); err != nil {
			t.Errorf("write: %v", err)
		}
	})
	err := postDeploy(t, fastRetryClient(t, srv.URL), WithIdempotencyKey(context.Background(), "k2"))
	if got := len(seen()); got != 4 {
		t.Fatalf("attempts = %d, want 4", got)
	}
	if err == nil || !strings.Contains(err.Error(), "cluster is unreachable") {
		t.Fatalf("the last response's message was lost: %v", err)
	}
}

func TestRequestCanBeSentTwice(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusOK) })
	c := fastRetryClient(t, srv.URL)
	req, err := c.NewRequest(http.MethodPost, "project/redeploy/p1", map[string]string{"branch": "main"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := c.Do(context.Background(), req, nil); err != nil {
			t.Fatal(err)
		}
	}
	got := seen()
	if len(got) != 2 || got[1].body == "" || got[1].body != got[0].body {
		t.Fatalf("second Do sent a different body: %+v", got)
	}
}

func TestErrorReportsTheAttemptsMade(t *testing.T) {
	srv, _ := retryServer(t, func(w http.ResponseWriter, _ int) { dropConnection(w) })
	err := postDeploy(t, fastRetryClient(t, srv.URL), context.Background())
	if err == nil || !strings.Contains(err.Error(), "after 1 attempt(s)") {
		t.Fatalf("want the real attempt count, got %v", err)
	}
}

func TestInFlightConflictTellsTheCallerToReuseTheKey(t *testing.T) {
	srv, _ := retryServer(t, func(w http.ResponseWriter, _ int) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Idempotency-Status", "processing")
		w.WriteHeader(http.StatusConflict)
		if _, err := w.Write([]byte(`{"error":"request with this idempotency key is already in flight; retry shortly"}`)); err != nil {
			t.Errorf("write: %v", err)
		}
	})
	err := postDeploy(t, fastRetryClient(t, srv.URL), WithIdempotencyKey(context.Background(), "k3"))
	if !IsIdempotencyKeyInFlight(err) {
		t.Fatalf("want an in-flight error, got %v", err)
	}
	if !strings.Contains(err.Error(), "same key") {
		t.Fatalf("the error must tell the caller to reuse the key: %v", err)
	}
}

func TestErrorFieldIsUsedWhenThereIsNoMessage(t *testing.T) {
	srv, _ := retryServer(t, func(w http.ResponseWriter, _ int) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		if _, err := w.Write([]byte(`{"error":"project is archived"}`)); err != nil {
			t.Errorf("write: %v", err)
		}
	})
	err := postDeploy(t, fastRetryClient(t, srv.URL), context.Background())
	if err == nil || !strings.Contains(err.Error(), "project is archived") {
		t.Fatalf("want the API's error text, got %v", err)
	}
}

type closeTracker struct {
	io.Reader
	closed bool
}

func (c *closeTracker) Close() error { c.closed = true; return nil }

func TestCallerBodyIsClosed(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, _ int) { w.WriteHeader(http.StatusOK) })
	c := fastRetryClient(t, srv.URL)
	req, err := c.NewRequest(http.MethodPost, "project/redeploy/p1", nil)
	if err != nil {
		t.Fatal(err)
	}
	const payload = `{"branch":"main"}`
	orig := &closeTracker{Reader: strings.NewReader(payload)}
	req.Body = orig
	req.ContentLength = int64(len(payload))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(payload)), nil }
	if _, err := c.Do(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if !orig.closed {
		t.Fatal("the caller's original body was left open")
	}
	if got := seen(); len(got) != 1 || got[0].body != payload {
		t.Fatalf("sent %+v", got)
	}
}

func TestInFlightWaitDoesNotUseRetries(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, n int) {
		if n <= 3 {
			w.Header().Set("X-Idempotency-Status", "processing")
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.Header().Set("X-Idempotency-Status", "cached")
		w.WriteHeader(http.StatusOK)
	})
	// One retry allowed, three "still running" answers: the wait must not
	// count against retries.
	c, err := NewClient(srv.URL, WithRetryConfig(&RetryConfig{MaxRetries: 1, RetryWaitMin: time.Millisecond, RetryWaitMax: time.Millisecond, InFlightWait: 10 * time.Second}))
	if err != nil {
		t.Fatal(err)
	}
	if err := postDeploy(t, c, WithIdempotencyKey(context.Background(), "k4")); err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	got := seen()
	if len(got) != 4 {
		t.Fatalf("asks = %d, want 4", len(got))
	}
	for _, r := range got {
		if r.key != "k4" {
			t.Fatalf("every ask must reuse the key, got %+v", got)
		}
	}
}

func TestInFlightWaitEndsWithAnInFlightError(t *testing.T) {
	srv, _ := retryServer(t, func(w http.ResponseWriter, _ int) {
		w.Header().Set("X-Idempotency-Status", "processing")
		w.WriteHeader(http.StatusConflict)
	})
	c, err := NewClient(srv.URL, WithRetryConfig(&RetryConfig{MaxRetries: 3, InFlightWait: 1200 * time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = postDeploy(t, c, WithIdempotencyKey(context.Background(), "k5"))
	if !IsIdempotencyKeyInFlight(err) {
		t.Fatalf("want an in-flight error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed < time.Second || elapsed > 5*time.Second {
		t.Fatalf("waited %v, want about the 1.2s budget", elapsed)
	}
}

func TestRetryConfigWithoutPolicyUsesTheDefault(t *testing.T) {
	srv, seen := retryServer(t, func(w http.ResponseWriter, n int) {
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	c, err := NewClient(srv.URL, WithRetryConfig(&RetryConfig{MaxRetries: 2, RetryWaitMin: time.Millisecond, RetryWaitMax: time.Millisecond}))
	if err != nil {
		t.Fatal(err)
	}
	req, err := c.NewRequest(http.MethodGet, "project/p1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(context.Background(), req, nil); err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if got := len(seen()); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}
