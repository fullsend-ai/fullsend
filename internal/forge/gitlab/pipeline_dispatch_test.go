package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestPipelineDispatchContext(t *testing.T) {
	for _, job := range []bool{false, true} {
		t.Run(map[bool]string{false: "PAT", true: "job token"}[job], func(t *testing.T) {
			client, err := New("test-token")
			if err != nil {
				t.Fatal(err)
			}
			create := func(ctx context.Context) error {
				if job {
					_, err := client.TriggerPipelineWithJobToken(ctx, "group", "project", "main", "test-job-token", nil)
					return err
				}
				_, err := client.CreatePipelineWithInputs(ctx, "group", "project", "main", nil)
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
			expired, cancelExpired := WithPipelineDispatchDeadline(caller, time.Now())
			defer cancelExpired()
			if err := create(expired); !errors.Is(err, context.DeadlineExceeded) || requests != 0 {
				t.Fatalf("expired budget: error %v, %d requests, want timeout before first request", err, requests)
			}
			ctx, cancel := WithPipelineDispatchDeadline(caller, time.Now().Add(time.Minute))
			defer cancel()
			if err := create(ctx); !errors.Is(err, context.Canceled) || requests != 1 {
				t.Fatalf("caller cancellation: error %v, %d requests, want one canceled create", err, requests)
			}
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
