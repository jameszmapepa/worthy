package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

const testRetryWait = 1500 * time.Millisecond

type scriptedTransport struct {
	statuses []int
	latency  time.Duration
	hits     int
}

func (s *scriptedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := sleep(req.Context(), s.latency); err != nil {
		return nil, err
	}
	status := s.statuses[min(s.hits, len(s.statuses)-1)]
	s.hits++
	rec := httptest.NewRecorder()
	rec.WriteHeader(status)
	_, _ = rec.WriteString(`{}`)
	return rec.Result(), nil
}

func scriptedClient(s *scriptedTransport) *Client {
	return NewClient(
		WithBaseURL("http://github.test"),
		WithHTTPClient(&http.Client{Transport: s}),
		WithRetry(6, testRetryWait),
		WithToken(""),
	)
}

type fetchFunc func(context.Context, *Client) error

func fetchers() map[string]fetchFunc {
	return map[string]fetchFunc{
		"get": func(ctx context.Context, c *Client) error { return c.get(ctx, "/x", nil) },
		"getRaw": func(ctx context.Context, c *Client) error {
			_, err := c.getRaw(ctx, "/x")
			return err
		},
	}
}

func TestServerError_EveryFetcherRetriesTwiceWithBackoff(t *testing.T) {
	statuses := []int{500, 501, 502, 503, 504, 599}
	for name, fetch := range fetchers() {
		for _, status := range statuses {
			t.Run(fmt.Sprintf("%s/%d", name, status), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					recovering := &scriptedTransport{statuses: []int{status, status, http.StatusOK}}
					if err := fetch(t.Context(), scriptedClient(recovering)); err != nil {
						t.Errorf("two %ds then 200: %v", status, err)
					}

					down := &scriptedTransport{statuses: []int{status}}
					start := time.Now()
					err := fetch(t.Context(), scriptedClient(down))

					var se *ServerError
					if !errors.As(err, &se) || se.Status != status {
						t.Errorf("err = %v, want *ServerError %d", err, status)
					}
					if down.hits != 3 {
						t.Errorf("requests = %d, want 3", down.hits)
					}
					if got := time.Since(start); got != 2*testRetryWait {
						t.Errorf("backoff = %v, want %v", got, 2*testRetryWait)
					}
				})
			})
		}
	}
}

func TestServerError_CancelledDuringBackoffStops(t *testing.T) {
	for name, fetch := range fetchers() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				time.AfterFunc(testRetryWait/2, cancel)
				down := &scriptedTransport{statuses: []int{504}}

				err := fetch(ctx, scriptedClient(down))

				if !errors.Is(err, context.Canceled) {
					t.Errorf("err = %v, want context.Canceled", err)
				}
				if down.hits != 1 {
					t.Errorf("requests = %d, want 1", down.hits)
				}
			})
		})
	}
}

func TestServerError_RetriedAfterAcceptedResponses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &scriptedTransport{statuses: []int{202, 202, 504, 200}}

		err := scriptedClient(script).get(t.Context(), "/stats", nil)
		if err != nil {
			t.Errorf("a 504 after two 202s must be retried: %v", err)
		}
		if script.hits != 4 {
			t.Errorf("requests = %d, want 4", script.hits)
		}
	})
}

func TestServerError_DoesNotSpendAcceptedRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &scriptedTransport{statuses: []int{504, 504, 202, 202, 202, 202, 202, 202, 200}}

		if err := scriptedClient(script).get(t.Context(), "/stats", nil); err != nil {
			t.Errorf("six 202 retries must remain after two 504s: %v", err)
		}
	})
}

func TestServerError_RetriesOnlyWithTwiceTheRetryCostLeft(t *testing.T) {
	const (
		latency   = 10 * time.Second
		threshold = latency + 2*(latency+testRetryWait)
	)
	cases := map[string]struct {
		deadline time.Duration
		wantHits int
	}{
		"just enough": {deadline: threshold, wantHits: 2},
		"just short":  {deadline: threshold - time.Millisecond, wantHits: 1},
	}
	for fetcher, fetch := range fetchers() {
		for name, tc := range cases {
			t.Run(fetcher+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
					defer cancel()
					slow := &scriptedTransport{statuses: []int{504}, latency: latency}

					err := fetch(ctx, scriptedClient(slow))

					var se *ServerError
					if !errors.As(err, &se) {
						t.Errorf("err = %v, want *ServerError before the deadline", err)
					}
					if slow.hits != tc.wantHits {
						t.Errorf("requests = %d, want %d", slow.hits, tc.wantHits)
					}
				})
			})
		}
	}
}
