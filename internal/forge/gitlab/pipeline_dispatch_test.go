package gitlab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPipelineDispatchContext_RejectsExpiredBudgetAndHonorsCallerCancellation(t *testing.T) {
	for _, job := range []bool{false, true} {
		t.Run(map[bool]string{false: "PAT", true: "job token"}[job], func(t *testing.T) {
			client, err := New("test-token")
			if err != nil {
				t.Fatal(err)
			}
			pc := NewPollClient(client)
			create := func(ctx context.Context, deadline time.Time) error {
				if job {
					_, _, err := pc.CreateChildPipelineWithInputs(ctx, deadline, "group", "project", "main", "test-job-token", nil)
					return err
				}
				_, _, err := pc.CreatePipelineWithInputs(ctx, deadline, "group", "project", "main", nil)
				return err
			}
			caller, cancelCaller := context.WithCancel(context.Background())
			defer cancelCaller()
			requests := 0
			client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				cancelCaller()
				select {
				case <-req.Context().Done():
					return nil, req.Context().Err()
				case <-time.After(time.Second):
					t.Fatal("caller cancellation did not reach the create")
					return nil, context.DeadlineExceeded
				}
			})
			if err := create(caller, time.Now()); !errors.Is(err, context.DeadlineExceeded) || requests != 0 {
				t.Fatalf("expired budget: error %v, %d requests, want timeout before first request", err, requests)
			}
			if err := create(caller, time.Now().Add(time.Minute)); !errors.Is(err, context.Canceled) || requests != 1 {
				t.Fatalf("caller cancellation: error %v, %d requests, want one canceled create", err, requests)
			}
		})
	}
}

// A 429 can wake the retry loop just as the dispatch window closes.
// The deadline applies to every attempt, including one after Retry-After.
func TestPipelineRetryDeadline_Retries429OnlyBeforeDeadline(t *testing.T) {
	for _, tc := range []struct {
		name         string
		budget       time.Duration
		wantRequests int
		wantErr      error
	}{
		{"before", 2 * time.Second, 2, nil},
		{"at deadline", time.Second, 1, context.DeadlineExceeded},
		{"after deadline", time.Second / 2, 1, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, err := New("test-token")
				if err != nil {
					t.Fatal(err)
				}
				requests := 0
				client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					requests++
					resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"1"}}, Body: http.NoBody}
					if requests > 1 {
						resp.StatusCode = http.StatusCreated
						resp.Body = io.NopCloser(strings.NewReader(`{"id":42}`))
					}
					return resp, nil
				})
				start := time.Now()
				_, _, err = NewPollClient(client).CreatePipelineWithInputs(t.Context(), start.Add(tc.budget), "group", "project", "main", nil)
				if !errors.Is(err, tc.wantErr) || requests != tc.wantRequests || time.Since(start) != min(tc.budget, time.Second) {
					t.Fatalf("got %d requests in %s with %v, want %d requests in %s with %v", requests, time.Since(start), err, tc.wantRequests, min(tc.budget, time.Second), tc.wantErr)
				}
			})
		})
	}
}

func TestIsPipelineCreationLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"GitLab sentence", &APIError{StatusCode: http.StatusBadRequest, Message: "base: Too many pipelines created in the last minute. Try again later."}, true},
		{"reworded sentence", &APIError{StatusCode: http.StatusBadRequest, Message: "Too many pipelines created in the last 60 seconds"}, true},
		{"wrapped", fmt.Errorf("create pipeline: %w", &APIError{StatusCode: http.StatusBadRequest, Message: "Too many pipelines created"}), true},
		{"other validation error", &APIError{StatusCode: http.StatusBadRequest, Message: "Reference not found"}, false},
		{"general rate limit", &APIError{StatusCode: http.StatusTooManyRequests, Message: "Too many pipelines created"}, false},
		{"not an API error", errors.New("Too many pipelines created"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPipelineCreationLimit(tc.err); got != tc.want {
				t.Errorf("IsPipelineCreationLimit(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
