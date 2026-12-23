package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jameszmapepa/worthy/internal/github"
)

const (
	gatewayTimeout = 10 * time.Second
	collectBudget  = 60 * time.Second
)

const repoPath = "/repos/acme/widget"

type slowGatewayTransport struct {
	next         http.Handler
	down         func(path string) bool
	repoFailures int
}

func (s *slowGatewayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	down := s.down(req.URL.Path)
	if req.URL.Path == repoPath && s.repoFailures > 0 {
		s.repoFailures--
		down = true
	}
	if !down {
		s.next.ServeHTTP(rec, req)
		return rec.Result(), nil
	}
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-time.After(gatewayTimeout):
		rec.WriteHeader(http.StatusGatewayTimeout)
		return rec.Result(), nil
	}
}

func TestCollect_SlowGatewayTimeoutsDegradeInsteadOfFailing(t *testing.T) {
	cases := map[string]struct {
		down        func(path string) bool
		wantPartial []string
	}{
		"both commit endpoints": {
			down: func(path string) bool {
				return path == repoPath+"/stats/commit_activity" || path == repoPath+"/commits"
			},
			wantPartial: []string{"commit_activity"},
		},
		"everything but the repository": {
			down: func(path string) bool { return path != repoPath },
			wantPartial: []string{
				"community_profile", "contributor_stats", "commit_activity", "releases", "workflows",
				"closed_pulls", "open_pulls", "issue_ttfr", "pr_cohort", "newcomer_labels",
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), collectBudget)
				defer cancel()
				transport := &slowGatewayTransport{next: fullRoutesHandler(perfNow, 0), down: tc.down}
				c := slowGatewayClient(transport)

				raw, err := Collect(ctx, c, "acme", "widget", perfNow)
				if err != nil {
					t.Fatalf("Collect must degrade, not fail: %v", err)
				}
				if !slices.Equal(raw.Partial, tc.wantPartial) {
					t.Errorf("partial = %s\nwant      %s", strings.Join(raw.Partial, ","), strings.Join(tc.wantPartial, ","))
				}
				if raw.Stars != 1500 {
					t.Errorf("stars = %d, want 1500 from the repository call", raw.Stars)
				}
			})
		})
	}
}

func slowGatewayClient(transport http.RoundTripper) *github.Client {
	return github.NewClient(
		github.WithBaseURL("http://github.test"),
		github.WithHTTPClient(&http.Client{Transport: transport, Timeout: 20 * time.Second}),
		github.WithRetry(6, 1500*time.Millisecond),
		github.WithToken(""),
	)
}

func busyRepository(t *testing.T, workflowFiles int) http.Handler {
	t.Helper()
	issues := make([]map[string]any, issueSampleCap)
	for i := range issues {
		issues[i] = map[string]any{
			"number": 100 + i, "comments": 2, "state": "open",
			"user": map[string]any{"login": "reporter"}, "created_at": perfNow.Add(-48 * time.Hour),
		}
	}
	workflows := make([]map[string]any, workflowFiles)
	for i := range workflows {
		workflows[i] = map[string]any{"state": "active", "path": fmt.Sprintf(".github/workflows/w%d.yml", i)}
	}
	base := fullRoutesHandler(perfNow, 0)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload any
		switch {
		case r.URL.Path == repoPath+"/issues" && r.URL.Query().Get("state") == "all":
			payload = issues
		case r.URL.Path == repoPath+"/actions/workflows":
			payload = map[string]any{"workflows": workflows}
		default:
			base(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(payload); err != nil {
			t.Errorf("encode %s: %v", r.URL.Path, err)
		}
	})
}

func isComments(path string) bool     { return strings.HasSuffix(path, "/comments") }
func isWorkflowFile(path string) bool { return strings.Contains(path, "/contents/") }

func TestCollect_QueuedCallsPastTheDeadlineDegrade(t *testing.T) {
	cases := map[string]struct {
		workflowFiles int
		repoFailures  int
		down          func(path string) bool
		wantPartial   []string
	}{
		"25 workflow files": {
			workflowFiles: 25, down: isWorkflowFile, wantPartial: []string{"workflow_safety"},
		},
		"comments and 13 workflow files": {
			workflowFiles: 13,
			down:          func(path string) bool { return isComments(path) || isWorkflowFile(path) },
			wantPartial:   []string{"workflow_safety", "issue_ttfr"},
		},
		"slow repository call, then everything": {
			workflowFiles: 5, repoFailures: 2,
			down: func(path string) bool { return path != repoPath },
			wantPartial: []string{
				"community_profile", "contributor_stats", "commit_activity", "releases", "workflows",
				"closed_pulls", "open_pulls", "issue_ttfr", "pr_cohort", "newcomer_labels",
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), collectBudget)
				defer cancel()
				transport := &slowGatewayTransport{
					next: busyRepository(t, tc.workflowFiles), down: tc.down, repoFailures: tc.repoFailures,
				}

				raw, err := Collect(ctx, slowGatewayClient(transport), "acme", "widget", perfNow)
				if err != nil {
					t.Fatalf("Collect must degrade, not fail: %v", err)
				}
				if !slices.Equal(raw.Partial, tc.wantPartial) {
					t.Errorf("partial = %v, want %v", raw.Partial, tc.wantPartial)
				}
				if raw.WorkflowsFetched {
					t.Error("WorkflowsFetched = true, want false when no workflow file was read")
				}
			})
		})
	}
}

func TestCollect_UnreadWorkflowFileIsNotReportedSafe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &slowGatewayTransport{
			next: fullRoutesHandler(perfNow, 0),
			down: func(path string) bool { return strings.HasSuffix(path, "/release.yml") },
		}

		raw, err := Collect(t.Context(), slowGatewayClient(transport), "acme", "widget", perfNow)
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if raw.WorkflowsFetched || !slices.Contains(raw.Partial, "workflow_safety") {
			t.Errorf("fetched = %v, partial = %v; an unread file must not count as inspected", raw.WorkflowsFetched, raw.Partial)
		}
	})
}

func TestCollect_OneUnreadCommentThreadMarksResponseTimePartial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &slowGatewayTransport{
			next: busyRepository(t, 1),
			down: func(path string) bool { return path == repoPath+"/issues/100/comments" },
		}

		raw, err := Collect(t.Context(), slowGatewayClient(transport), "acme", "widget", perfNow)
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
		if !slices.Contains(raw.Partial, "issue_ttfr") {
			t.Errorf("partial = %v, want issue_ttfr when one thread is unread", raw.Partial)
		}
	})
}

func TestCollect_CancellationStillAborts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(gatewayTimeout/2, cancel)
		transport := &slowGatewayTransport{
			next: busyRepository(t, 25),
			down: func(path string) bool { return isComments(path) || isWorkflowFile(path) },
		}

		if _, err := Collect(ctx, slowGatewayClient(transport), "acme", "widget", perfNow); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	})
}
