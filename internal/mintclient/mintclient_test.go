package mintclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/mintcore/mintconsts"
	"github.com/fullsend-ai/fullsend/internal/oidcfetch"
)

func init() {
	retryBaseDelay = 0
}

func TestMintToken_HappyPath(t *testing.T) {
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "bearer test-request-token" {
			t.Errorf("OIDC auth header = %q, want %q", got, "bearer test-request-token")
		}
		if got := r.URL.Query().Get("audience"); got != "fullsend-mint" {
			t.Errorf("audience = %q, want %q", got, "fullsend-mint")
		}
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "oidc-jwt-value"})
	}))
	defer oidcServer.Close()

	mintServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		if r.URL.Path != "/v1/token" {
			t.Errorf("path = %q, want /v1/token", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer oidc-jwt-value" {
			t.Errorf("mint auth header = %q, want %q", got, "Bearer oidc-jwt-value")
		}

		var body mintRequestBody
		json.NewDecoder(r.Body).Decode(&body)
		if body.Role != "triage" {
			t.Errorf("role = %q, want %q", body.Role, "triage")
		}
		if len(body.Repos) != 1 || body.Repos[0] != "my-repo" {
			t.Errorf("repos = %v, want [my-repo]", body.Repos)
		}

		json.NewEncoder(w).Encode(MintResult{
			Token:     "ghu_test_token",
			ExpiresAt: "2026-06-11T23:30:00Z",
		})
	}))
	defer mintServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?dummy=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "test-request-token"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	result, err := MintToken(context.Background(), MintRequest{
		MintURL: mintServer.URL,
		Role:    "triage",
		Repos:   []string{"my-repo"},
	})
	if err != nil {
		t.Fatalf("MintToken() error = %v", err)
	}
	if result.Token != "ghu_test_token" {
		t.Errorf("token = %q, want %q", result.Token, "ghu_test_token")
	}
	if result.ExpiresAt != "2026-06-11T23:30:00Z" {
		t.Errorf("expires_at = %q, want %q", result.ExpiresAt, "2026-06-11T23:30:00Z")
	}
}

func TestMintToken_CrossOrgTarget(t *testing.T) {
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "oidc-jwt-value"})
	}))
	defer oidcServer.Close()

	mintServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body mintRequestBody
		json.NewDecoder(r.Body).Decode(&body)
		if body.Role != "e2e" {
			t.Errorf("role = %q, want %q", body.Role, "e2e")
		}
		if body.TargetOrg != "halfsend-01" {
			t.Errorf("target_org = %q, want %q", body.TargetOrg, "halfsend-01")
		}
		if len(body.Repos) != 1 || body.Repos[0] != "*" {
			t.Errorf("repos = %v, want [\"*\"] for installation-wide e2e token", body.Repos)
		}

		json.NewEncoder(w).Encode(MintResult{
			Token:     "ghu_e2e_token",
			ExpiresAt: "2026-06-11T23:30:00Z",
		})
	}))
	defer mintServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?dummy=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "test-request-token"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	result, err := MintToken(context.Background(), MintRequest{
		MintURL:   mintServer.URL,
		Role:      "e2e",
		Repos:     []string{"*"},
		TargetOrg: "halfsend-01",
	})
	if err != nil {
		t.Fatalf("MintToken() error = %v", err)
	}
	if result.Token != "ghu_e2e_token" {
		t.Errorf("token = %q, want %q", result.Token, "ghu_e2e_token")
	}
}

func TestMintToken_OmittedRepos_Rejected(t *testing.T) {
	_, err := MintToken(context.Background(), MintRequest{
		MintURL: "https://mint.example.com",
		Role:    "triage",
	})
	if err == nil {
		t.Fatal("MintToken() expected error for omitted repos, got nil")
	}
	if !strings.Contains(err.Error(), "repos is required") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMintToken_CustomAudience(t *testing.T) {
	var gotAudience string
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAudience = r.URL.Query().Get("audience")
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "jwt"})
	}))
	defer oidcServer.Close()

	mintServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(MintResult{Token: "tok", ExpiresAt: "2026-01-01T00:00:00Z"})
	}))
	defer mintServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?dummy=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	_, err := MintToken(context.Background(), MintRequest{
		MintURL:  mintServer.URL,
		Role:     "triage",
		Repos:    []string{"repo"},
		Audience: "custom-aud",
	})
	if err != nil {
		t.Fatalf("MintToken() error = %v", err)
	}
	if gotAudience != "custom-aud" {
		t.Errorf("audience = %q, want %q", gotAudience, "custom-aud")
	}
}

func TestMintToken_ValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		req  MintRequest
		want string
	}{
		{"empty mint URL", MintRequest{Role: "triage", Repos: []string{"r"}}, "mint URL is required"},
		{"non-HTTPS mint URL", MintRequest{MintURL: "http://example.com", Role: "triage", Repos: []string{"r"}}, "mint URL must use HTTPS"},
		{"empty role", MintRequest{MintURL: "https://mint.example.com", Repos: []string{"r"}}, "role is required"},
		{"empty repos", MintRequest{MintURL: "https://mint.example.com", Role: "triage"}, "repos is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := MintToken(context.Background(), tt.req)
			if err == nil {
				t.Fatal("expected error")
			}
			if got := err.Error(); got != tt.want {
				t.Errorf("error = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMintToken_MissingOIDCEnvVars(t *testing.T) {
	origEnv := envLookup
	defer func() { envLookup = origEnv }()

	t.Run("missing request URL", func(t *testing.T) {
		envLookup = func(key string) string { return "" }
		_, err := MintToken(context.Background(), MintRequest{
			MintURL: "https://mint.example.com",
			Role:    "triage",
			Repos:   []string{"r"},
		})
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), "ACTIONS_ID_TOKEN_REQUEST_URL not set") {
			t.Errorf("error = %q, want to contain ACTIONS_ID_TOKEN_REQUEST_URL", err.Error())
		}
	})

	t.Run("missing request token", func(t *testing.T) {
		envLookup = func(key string) string {
			if key == "ACTIONS_ID_TOKEN_REQUEST_URL" {
				return "http://oidc"
			}
			return ""
		}
		_, err := MintToken(context.Background(), MintRequest{
			MintURL: "https://mint.example.com",
			Role:    "triage",
			Repos:   []string{"r"},
		})
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), "ACTIONS_ID_TOKEN_REQUEST_TOKEN not set") {
			t.Errorf("error = %q, want to contain ACTIONS_ID_TOKEN_REQUEST_TOKEN", err.Error())
		}
	})
}

func TestMintToken_OIDCEndpointFailure(t *testing.T) {
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer oidcServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	_, err := MintToken(context.Background(), MintRequest{
		MintURL: "https://mint.example.com",
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("error = %q, want to contain HTTP 500", err.Error())
	}
}

func TestMintToken_OIDCEmptyToken(t *testing.T) {
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: ""})
	}))
	defer oidcServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	_, err := MintToken(context.Background(), MintRequest{
		MintURL: "https://mint.example.com",
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "empty token") {
		t.Errorf("error = %q, want to contain 'empty token'", err.Error())
	}
}

func TestMintToken_OIDCNetworkError(t *testing.T) {
	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return "http://127.0.0.1:1?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	_, err := MintToken(context.Background(), MintRequest{
		MintURL: "https://mint.example.com",
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "requesting OIDC token") {
		t.Errorf("error = %q, want to contain 'requesting OIDC token'", err.Error())
	}
}

func TestMintToken_OIDCInvalidJSON(t *testing.T) {
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not json"))
	}))
	defer oidcServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	_, err := MintToken(context.Background(), MintRequest{
		MintURL: "https://mint.example.com",
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "parsing response") {
		t.Errorf("error = %q, want to contain 'parsing response'", err.Error())
	}
}

func TestMintToken_MintNetworkError(t *testing.T) {
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "jwt"})
	}))
	defer oidcServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	_, err := MintToken(context.Background(), MintRequest{
		MintURL: "http://127.0.0.1:1",
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "requesting token") {
		t.Errorf("error = %q, want to contain 'requesting token'", err.Error())
	}
}

func TestMintToken_MintServiceFailure(t *testing.T) {
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "jwt"})
	}))
	defer oidcServer.Close()

	tests := []struct {
		name       string
		handler    http.HandlerFunc
		wantSubstr string
	}{
		{
			"401 unauthorized",
			func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
			"HTTP 401",
		},
		{
			"500 internal error",
			func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
			"HTTP 500",
		},
		{
			"empty token in response",
			func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(MintResult{Token: ""})
			},
			"empty token",
		},
		{
			"invalid JSON",
			func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("not json"))
			},
			"parsing response",
		},
	}

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mintServer := httptest.NewServer(tt.handler)
			defer mintServer.Close()

			_, err := MintToken(context.Background(), MintRequest{
				MintURL: mintServer.URL,
				Role:    "triage",
				Repos:   []string{"r"},
			})
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tt.wantSubstr) {
				t.Errorf("error = %q, want to contain %q", err.Error(), tt.wantSubstr)
			}
		})
	}
}

func TestMintToken_RetriesOn500(t *testing.T) {
	var attempts int
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "jwt"})
	}))
	defer oidcServer.Close()

	mintServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(MintResult{Token: "tok", ExpiresAt: "2026-01-01T00:00:00Z"})
	}))
	defer mintServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	result, err := MintToken(context.Background(), MintRequest{
		MintURL: mintServer.URL,
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err != nil {
		t.Fatalf("expected success after retries, got: %v", err)
	}
	if result.Token != "tok" {
		t.Errorf("token = %q, want %q", result.Token, "tok")
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
}

// The mint answers 503 when it could not fetch GitHub's OIDC signing keys
// to check the token (#9358). That is retried like any 5xx, and a later
// success surfaces no error.
func TestMintToken_RetriesKeyFetch503(t *testing.T) {
	var attempts int
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "jwt"})
	}))
	defer oidcServer.Close()

	mintServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{
				"error": "OIDC signing key fetch failed; the token was not checked, retry later",
			})
			return
		}
		json.NewEncoder(w).Encode(MintResult{Token: "tok", ExpiresAt: "2026-01-01T00:00:00Z"})
	}))
	defer mintServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	result, err := MintToken(context.Background(), MintRequest{
		MintURL: mintServer.URL,
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err != nil {
		t.Fatalf("expected success after a 503, got: %v", err)
	}
	if result.Token != "tok" {
		t.Errorf("token = %q, want %q", result.Token, "tok")
	}
	if attempts != 2 {
		t.Errorf("attempts = %d, want 2", attempts)
	}
}

func TestMintToken_RetryRespectsContextCancel(t *testing.T) {
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "jwt"})
	}))
	defer oidcServer.Close()

	mintServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer mintServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := MintToken(ctx, MintRequest{
		MintURL: mintServer.URL,
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestMintToken_DoesNotRetryOn4xx(t *testing.T) {
	var attempts int
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "jwt"})
	}))
	defer oidcServer.Close()

	mintServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer mintServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	_, err := MintToken(context.Background(), MintRequest{
		MintURL: mintServer.URL,
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if attempts != 1 {
		t.Errorf("4xx should not retry: attempts = %d, want 1", attempts)
	}
}

func TestMintToken_LevelPassedToMint(t *testing.T) {
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "oidc-jwt-value"})
	}))
	defer oidcServer.Close()

	var gotLevel string
	mintServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body mintRequestBody
		json.NewDecoder(r.Body).Decode(&body)
		gotLevel = body.Level
		json.NewEncoder(w).Encode(MintResult{Token: "tok", ExpiresAt: "2026-01-01T00:00:00Z"})
	}))
	defer mintServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?dummy=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "test-request-token"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	_, err := MintToken(context.Background(), MintRequest{
		MintURL: mintServer.URL,
		Role:    "coder",
		Level:   "write",
		Repos:   []string{"my-repo"},
	})
	if err != nil {
		t.Fatalf("MintToken() error = %v", err)
	}
	if gotLevel != "write" {
		t.Errorf("level = %q, want %q", gotLevel, "write")
	}
}

func TestMintToken_LevelOmitted(t *testing.T) {
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "oidc-jwt-value"})
	}))
	defer oidcServer.Close()

	var gotLevel string
	mintServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body mintRequestBody
		json.NewDecoder(r.Body).Decode(&body)
		gotLevel = body.Level
		json.NewEncoder(w).Encode(MintResult{Token: "tok", ExpiresAt: "2026-01-01T00:00:00Z"})
	}))
	defer mintServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?dummy=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "test-request-token"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	_, err := MintToken(context.Background(), MintRequest{
		MintURL: mintServer.URL,
		Role:    "coder",
		Repos:   []string{"my-repo"},
	})
	if err != nil {
		t.Fatalf("MintToken() error = %v", err)
	}
	// Level should be empty when not specified (server defaults to "write" — temporary compatibility default).
	if gotLevel != "" {
		t.Errorf("level = %q, want empty (omitted)", gotLevel)
	}
}

func TestMintToken_LocalhostHTTPAllowed(t *testing.T) {
	origEnv := envLookup
	envLookup = func(key string) string { return "" }
	defer func() { envLookup = origEnv }()

	_, err := MintToken(context.Background(), MintRequest{
		MintURL: "http://localhost:8080",
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "HTTPS") {
		t.Errorf("localhost HTTP should be allowed, got: %v", err)
	}
}

// TestMintToken_SurvivesTransientFailuresWithinMaxMintDuration proves a
// caller bounding MintToken with a context.WithTimeout(ctx, MaxMintDuration)
// deadline (as the post-script remint does, #7231) survives several
// transient 5xx responses across both the OIDC exchange and the mint call,
// rather than the deadline cutting retries short mid-backoff. retryBaseDelay
// is shortened (from the package-wide 0 set by init, to a small positive
// value here) so the exponential backoff between attempts actually runs,
// instead of the test passing vacuously with instantaneous retries.
func TestMintToken_SurvivesTransientFailuresWithinMaxMintDuration(t *testing.T) {
	origDelay := retryBaseDelay
	retryBaseDelay = 10 * time.Millisecond
	defer func() { retryBaseDelay = origDelay }()

	var oidcAttempts int
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oidcAttempts++
		if oidcAttempts < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "jwt"})
	}))
	defer oidcServer.Close()

	var mintAttempts int
	mintServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mintAttempts++
		if mintAttempts < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		json.NewEncoder(w).Encode(MintResult{Token: "ghu_after_retries", ExpiresAt: "2026-01-01T00:00:00Z"})
	}))
	defer mintServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	ctx, cancel := context.WithTimeout(context.Background(), MaxMintDuration)
	defer cancel()

	start := time.Now()
	result, err := MintToken(ctx, MintRequest{
		MintURL: mintServer.URL,
		Role:    "triage",
		Repos:   []string{"r"},
	})
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("MintToken() error = %v, want success after transient failures within MaxMintDuration", err)
	}
	if result.Token != "ghu_after_retries" {
		t.Errorf("token = %q, want %q", result.Token, "ghu_after_retries")
	}
	if oidcAttempts != 2 {
		t.Errorf("oidcAttempts = %d, want 2 (one transient 5xx then success)", oidcAttempts)
	}
	if mintAttempts != 3 {
		t.Errorf("mintAttempts = %d, want 3 (two transient 5xx then success)", mintAttempts)
	}
	if elapsed >= MaxMintDuration {
		t.Errorf("MintToken took %s, want comfortably under MaxMintDuration (%s)", elapsed, MaxMintDuration)
	}
}

func TestDefaultAudienceMatchesMintconsts(t *testing.T) {
	t.Parallel()
	if defaultAudience != mintconsts.OIDCAudience {
		t.Fatalf("defaultAudience = %q, want mintconsts.OIDCAudience %q", defaultAudience, mintconsts.OIDCAudience)
	}
}

func TestQueryStatus_OIDCPath(t *testing.T) {
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "oidc-jwt"})
	}))
	defer oidcServer.Close()

	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %q, want GET", r.Method)
		}
		if r.URL.Path != "/v1/status" {
			t.Errorf("path = %q, want /v1/status", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer oidc-jwt" {
			t.Errorf("auth = %q, want %q", got, "Bearer oidc-jwt")
		}
		json.NewEncoder(w).Encode(StatusResult{
			Org:     "acme",
			Roles:   []string{"coder", "triage"},
			Version: "1.0.0",
		})
	}))
	defer statusServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	result, method, err := QueryStatus(context.Background(), StatusRequest{
		MintURL: statusServer.URL,
	}, nil)
	if err != nil {
		t.Fatalf("QueryStatus() error = %v", err)
	}
	if method != StatusAuthOIDC {
		t.Errorf("method = %q, want %q", method, StatusAuthOIDC)
	}
	if result.Org != "acme" {
		t.Errorf("org = %q, want %q", result.Org, "acme")
	}
	if len(result.Roles) != 2 {
		t.Errorf("roles = %v, want 2 roles", result.Roles)
	}
	if result.Version != "1.0.0" {
		t.Errorf("version = %q, want %q", result.Version, "1.0.0")
	}
}

func TestQueryStatus_GitHubTokenPath(t *testing.T) {
	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer ghp-test" {
			t.Errorf("auth = %q, want %q", got, "Bearer ghp-test")
		}
		json.NewEncoder(w).Encode(StatusResult{
			Roles:             []string{"coder"},
			WorkflowHostRepos: []string{"fullsend-ai/fullsend"},
			Version:           "2.0.0",
		})
	}))
	defer statusServer.Close()

	// No OIDC env vars → falls through to GitHub token.
	origEnv := envLookup
	envLookup = func(key string) string { return "" }
	defer func() { envLookup = origEnv }()

	result, method, err := QueryStatus(context.Background(), StatusRequest{
		MintURL: statusServer.URL,
	}, func() (string, error) { return "ghp-test", nil })
	if err != nil {
		t.Fatalf("QueryStatus() error = %v", err)
	}
	if method != StatusAuthGitHub {
		t.Errorf("method = %q, want %q", method, StatusAuthGitHub)
	}
	if result.Org != "" {
		t.Errorf("org = %q, want empty on the GitHub token path", result.Org)
	}
	if len(result.Roles) != 1 || result.Roles[0] != "coder" {
		t.Errorf("roles = %v, want [coder]", result.Roles)
	}
	if len(result.WorkflowHostRepos) != 1 || result.WorkflowHostRepos[0] != "fullsend-ai/fullsend" {
		t.Errorf("workflow_host_repos = %v, want [fullsend-ai/fullsend]", result.WorkflowHostRepos)
	}
	if result.Version != "2.0.0" {
		t.Errorf("version = %q, want %q", result.Version, "2.0.0")
	}
}

func TestQueryStatus_OIDCFallsBackToGitHub(t *testing.T) {
	var calls int
	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		auth := r.Header.Get("Authorization")
		if auth == "Bearer oidc-jwt" {
			// OIDC token rejected by server.
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]string{"error": "auth failed"})
			return
		}
		if auth == "Bearer ghp-fallback" {
			json.NewEncoder(w).Encode(StatusResult{
				Roles: []string{"triage"},
			})
			return
		}
		t.Errorf("unexpected auth header: %q", auth)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer statusServer.Close()

	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "oidc-jwt"})
	}))
	defer oidcServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	result, method, err := QueryStatus(context.Background(), StatusRequest{
		MintURL: statusServer.URL,
	}, func() (string, error) { return "ghp-fallback", nil })
	if err != nil {
		t.Fatalf("QueryStatus() error = %v", err)
	}
	if method != StatusAuthGitHub {
		t.Errorf("method = %q, want %q", method, StatusAuthGitHub)
	}
	if len(result.Roles) != 1 || result.Roles[0] != "triage" {
		t.Errorf("roles = %v, want [triage]", result.Roles)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2 (one OIDC, one GitHub)", calls)
	}
}

func TestQueryStatus_OIDCContextCanceledSkipsGitHubFallback(t *testing.T) {
	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected call to status endpoint")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer statusServer.Close()

	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected call to OIDC endpoint")
	}))
	defer oidcServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcServer.URL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	defer func() { envLookup = origEnv }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	fallbackCalled := false
	_, _, err := QueryStatus(ctx, StatusRequest{
		MintURL: statusServer.URL,
	}, func() (string, error) {
		fallbackCalled = true
		return "ghp-test", nil
	})
	if err == nil {
		t.Fatal("expected error when context is canceled during OIDC fetch")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want to wrap context.Canceled", err)
	}
	if fallbackCalled {
		t.Error("resolveGitHubToken should not be called when OIDC fetch is canceled")
	}
}

func TestQueryStatus_AllMethodsFail(t *testing.T) {
	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"error": "auth failed"})
	}))
	defer statusServer.Close()

	// No OIDC env vars, and GitHub token also rejected.
	origEnv := envLookup
	envLookup = func(key string) string { return "" }
	defer func() { envLookup = origEnv }()

	_, _, err := QueryStatus(context.Background(), StatusRequest{
		MintURL: statusServer.URL,
	}, func() (string, error) { return "ghp-bad", nil })
	if err == nil {
		t.Fatal("expected error when all auth methods fail")
	}
	if !strings.Contains(err.Error(), "authentication failed") {
		t.Errorf("error = %q, want to contain 'authentication failed'", err.Error())
	}
	if !strings.Contains(err.Error(), "OIDC") {
		t.Errorf("error = %q, want to list OIDC attempt", err.Error())
	}
	if !strings.Contains(err.Error(), "GitHub token") {
		t.Errorf("error = %q, want to list GitHub token attempt", err.Error())
	}
}

func TestQueryStatus_ResolveGitHubTokenErrors(t *testing.T) {
	// No OIDC env vars, and resolveGitHubToken itself returns an error
	// (as opposed to succeeding with an empty or rejected token).
	origEnv := envLookup
	envLookup = func(key string) string { return "" }
	defer func() { envLookup = origEnv }()

	_, _, err := QueryStatus(context.Background(), StatusRequest{
		MintURL: "https://mint.example.com",
	}, func() (string, error) { return "", fmt.Errorf("gh auth token: not logged in") })
	if err == nil {
		t.Fatal("expected error when resolveGitHubToken fails")
	}
	if !strings.Contains(err.Error(), "authentication failed") {
		t.Errorf("error = %q, want to contain 'authentication failed'", err.Error())
	}
	if !strings.Contains(err.Error(), "not logged in") {
		t.Errorf("error = %q, want to list the resolveGitHubToken error", err.Error())
	}
}

func TestQueryStatus_NoResolveFunc(t *testing.T) {
	// No OIDC and no resolveGitHubToken func.
	origEnv := envLookup
	envLookup = func(key string) string { return "" }
	defer func() { envLookup = origEnv }()

	_, _, err := QueryStatus(context.Background(), StatusRequest{
		MintURL: "https://mint.example.com",
	}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "authentication failed") {
		t.Errorf("error = %q, want to contain 'authentication failed'", err.Error())
	}
}

func TestQueryStatus_ValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		req  StatusRequest
		want string
	}{
		{"empty mint URL", StatusRequest{}, "mint URL is required"},
		{"non-HTTPS mint URL", StatusRequest{MintURL: "http://example.com"}, "mint URL must use HTTPS"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := QueryStatus(context.Background(), tt.req, nil)
			if err == nil {
				t.Fatal("expected error")
			}
			if got := err.Error(); got != tt.want {
				t.Errorf("error = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestQueryStatus_Non401ErrorIsTerminal(t *testing.T) {
	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": "forbidden"})
	}))
	defer statusServer.Close()

	origEnv := envLookup
	envLookup = func(key string) string { return "" }
	defer func() { envLookup = origEnv }()

	ghCalled := false
	_, _, err := QueryStatus(context.Background(), StatusRequest{
		MintURL: statusServer.URL,
	}, func() (string, error) {
		ghCalled = true
		return "ghp-test", nil
	})
	if err == nil {
		t.Fatal("expected error on 403")
	}
	// 403 from GitHub token should be terminal (not fall through).
	if !strings.Contains(err.Error(), "HTTP 403") {
		t.Errorf("error = %q, want to contain HTTP 403", err.Error())
	}
	// Since there are no OIDC env vars, GitHub token is the first (and only)
	// attempt. The 403 should terminate without trying anything else.
	if !ghCalled {
		t.Error("expected GitHub token resolver to be called")
	}
}

func TestHasOIDCEnv(t *testing.T) {
	origEnv := envLookup
	defer func() { envLookup = origEnv }()

	t.Run("both set", func(t *testing.T) {
		envLookup = func(key string) string {
			switch key {
			case "ACTIONS_ID_TOKEN_REQUEST_URL":
				return "http://oidc"
			case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
				return "tok"
			default:
				return ""
			}
		}
		if !hasOIDCEnv() {
			t.Error("hasOIDCEnv() = false, want true")
		}
	})

	t.Run("URL missing", func(t *testing.T) {
		envLookup = func(key string) string {
			if key == "ACTIONS_ID_TOKEN_REQUEST_TOKEN" {
				return "tok"
			}
			return ""
		}
		if hasOIDCEnv() {
			t.Error("hasOIDCEnv() = true, want false")
		}
	})

	t.Run("token missing", func(t *testing.T) {
		envLookup = func(key string) string {
			if key == "ACTIONS_ID_TOKEN_REQUEST_URL" {
				return "http://oidc"
			}
			return ""
		}
		if hasOIDCEnv() {
			t.Error("hasOIDCEnv() = true, want false")
		}
	})

	t.Run("neither set", func(t *testing.T) {
		envLookup = func(key string) string { return "" }
		if hasOIDCEnv() {
			t.Error("hasOIDCEnv() = true, want false")
		}
	})
}

// useOIDCServer points the OIDC env vars at oidcURL for the duration of t.
func useOIDCServer(t *testing.T, oidcURL string) {
	t.Helper()
	origEnv := envLookup
	envLookup = func(key string) string {
		switch key {
		case "ACTIONS_ID_TOKEN_REQUEST_URL":
			return oidcURL + "?d=1"
		case "ACTIONS_ID_TOKEN_REQUEST_TOKEN":
			return "tok"
		default:
			return ""
		}
	}
	t.Cleanup(func() { envLookup = origEnv })
}

func newMintServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(MintResult{Token: "tok", ExpiresAt: "2026-01-01T00:00:00Z"})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestMintToken_OIDCRetriesThroughLongOutage covers #8276: the OIDC
// endpoint returning 503 for most of the retry budget must not fail the
// mint as long as it recovers before the budget runs out.
func TestMintToken_OIDCRetriesThroughLongOutage(t *testing.T) {
	var oidcAttempts atomic.Int32
	failures := int32(oidcRetry.MaxAttempts - 1)
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if oidcAttempts.Add(1) <= failures {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "jwt"})
	}))
	defer oidcServer.Close()
	useOIDCServer(t, oidcServer.URL)

	result, err := MintToken(context.Background(), MintRequest{
		MintURL: newMintServer(t).URL,
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err != nil {
		t.Fatalf("MintToken() error = %v, want success after %d OIDC 503s", err, failures)
	}
	if result.Token != "tok" {
		t.Errorf("token = %q, want %q", result.Token, "tok")
	}
	if got := oidcAttempts.Load(); got != failures+1 {
		t.Errorf("oidcAttempts = %d, want %d", got, failures+1)
	}
}

func TestMintToken_OIDCPersistent503ReportsAttempts(t *testing.T) {
	var oidcAttempts atomic.Int32
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oidcAttempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer oidcServer.Close()
	useOIDCServer(t, oidcServer.URL)

	_, err := MintToken(context.Background(), MintRequest{
		MintURL: newMintServer(t).URL,
		Role:    "triage",
		Repos:   []string{"r"},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if got := int(oidcAttempts.Load()); got != oidcRetry.MaxAttempts {
		t.Errorf("oidcAttempts = %d, want %d", got, oidcRetry.MaxAttempts)
	}
	wantAttempts := fmt.Sprintf("after %d attempts", oidcRetry.MaxAttempts)
	if !strings.Contains(err.Error(), wantAttempts) {
		t.Errorf("error = %q, want to contain %q", err.Error(), wantAttempts)
	}
	if !strings.Contains(err.Error(), "HTTP 503") {
		t.Errorf("error = %q, want to contain last status HTTP 503", err.Error())
	}
}

// A 429 from the OIDC endpoint is retried, matching the CLI's OIDC refresh.
func TestMintToken_OIDC429Retried(t *testing.T) {
	var oidcAttempts atomic.Int32
	oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if oidcAttempts.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		json.NewEncoder(w).Encode(oidcTokenResponse{Value: "jwt"})
	}))
	defer oidcServer.Close()
	useOIDCServer(t, oidcServer.URL)

	if _, err := MintToken(context.Background(), MintRequest{
		MintURL: newMintServer(t).URL,
		Role:    "triage",
		Repos:   []string{"r"},
	}); err != nil {
		t.Fatalf("MintToken() error = %v, want success after one OIDC 429", err)
	}
	if got := oidcAttempts.Load(); got != 2 {
		t.Errorf("oidcAttempts = %d, want 2", got)
	}
}

func TestMintToken_OIDC4xxNotRetried(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var oidcAttempts atomic.Int32
			oidcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				oidcAttempts.Add(1)
				w.WriteHeader(status)
			}))
			defer oidcServer.Close()
			useOIDCServer(t, oidcServer.URL)

			_, err := MintToken(context.Background(), MintRequest{
				MintURL: newMintServer(t).URL,
				Role:    "triage",
				Repos:   []string{"r"},
			})
			if err == nil {
				t.Fatal("expected error")
			}
			if got := oidcAttempts.Load(); got != 1 {
				t.Errorf("oidcAttempts = %d, want 1 (no retry on HTTP %d)", got, status)
			}
			if want := fmt.Sprintf("HTTP %d", status); !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want to contain %q", err.Error(), want)
			}
		})
	}
}

// TestOIDCRetryUsesSharedPolicy pins oidcRetry to the schedule it shares
// with the Vertex credential setup (oidcfetch.DefaultRetryPolicy).
func TestOIDCRetryUsesSharedPolicy(t *testing.T) {
	want := oidcfetch.DefaultRetryPolicy
	got := withBaseDelay(oidcRetry)
	if got.MaxAttempts != want.MaxAttempts || got.MaxDelay != want.MaxDelay || got.Window != want.Window {
		t.Errorf("oidcRetry = {MaxAttempts:%d MaxDelay:%s Window:%s}, want the shared {%d %s %s}",
			got.MaxAttempts, got.MaxDelay, got.Window, want.MaxAttempts, want.MaxDelay, want.Window)
	}
	if got.BaseDelay != retryBaseDelay {
		t.Errorf("withBaseDelay(oidcRetry).BaseDelay = %s, want retryBaseDelay %s", got.BaseDelay, retryBaseDelay)
	}
	if got.Jitter == nil {
		t.Error("oidcRetry.Jitter is nil, want jittered OIDC retries (#10189)")
	}
}

// TestOIDCRetryFitsMaxMintDuration checks the production schedules: the
// OIDC retry window covers about a minute, and that window plus one final
// OIDC attempt hanging for the full client timeout plus callMint's
// backoff stays under MaxMintDuration.
func TestOIDCRetryFitsMaxMintDuration(t *testing.T) {
	if oidcRetry.Window < 55*time.Second {
		t.Errorf("oidcRetry.Window = %s, want about a minute (>= 55s)", oidcRetry.Window)
	}

	// Walk oidcRetry's schedule with fast failures at the production base
	// delay of 1s: the last attempt must start at the window boundary, and
	// the window, not maxAttempts, must be what ends the retries.
	origDelay := retryBaseDelay
	retryBaseDelay = time.Second
	defer func() { retryBaseDelay = origDelay }()
	schedule := withBaseDelay(oidcRetry)
	// The production policy is jittered; walk the unjittered schedule so
	// the check is deterministic. The jitter only shortens delays.
	if schedule.Jitter == nil {
		t.Error("oidcRetry.Jitter is nil, want jittered OIDC retries (#10189)")
	}
	schedule.Jitter = nil
	var lastStart time.Duration
	attempts := 1
	for ; attempts < oidcRetry.MaxAttempts; attempts++ {
		d, ok := schedule.NextDelay(attempts, lastStart)
		if !ok {
			break
		}
		lastStart += d
	}
	if lastStart != oidcRetry.Window {
		t.Errorf("fast-failing OIDC retries start their last attempt at %s, want the window boundary %s", lastStart, oidcRetry.Window)
	}
	if attempts >= oidcRetry.MaxAttempts {
		t.Errorf("fast-failing OIDC retries used all %d attempts; maxAttempts, not the window, ended them", oidcRetry.MaxAttempts)
	}

	var mintBackoff time.Duration
	for i := 0; i < callMintMaxAttempts-1; i++ {
		mintBackoff += time.Duration(1<<uint(i)) * time.Second
	}

	clientTimeout := httpClient.(*http.Client).Timeout
	total := oidcRetry.Window + clientTimeout + mintBackoff
	if total >= MaxMintDuration {
		t.Errorf("OIDC window %s + client timeout %s + callMint backoff %s = %s, want < MaxMintDuration (%s)",
			oidcRetry.Window, clientTimeout, mintBackoff, total, MaxMintDuration)
	}
}

// TestOIDCRetry_WindowEndsRetriesAtAnyJitter checks the production jittered
// policy at the minimum, an intermediate and the maximum jitter draw: with
// fast failures the retry window, not the MaxAttempts backstop, must end the
// retries, so the last attempt starts at the window boundary.
func TestOIDCRetry_WindowEndsRetriesAtAnyJitter(t *testing.T) {
	origDelay := retryBaseDelay
	retryBaseDelay = time.Second
	defer func() { retryBaseDelay = origDelay }()

	p := withBaseDelay(oidcRetry)
	if p.Jitter == nil {
		t.Fatal("oidcRetry.Jitter is nil, want jittered OIDC retries (#10189)")
	}
	// Recovery just before the window closes.
	const recoversAt = 55 * time.Second

	for name, jitter := range map[string]func(time.Duration) time.Duration{
		"min": func(d time.Duration) time.Duration { return d / 2 },
		"mid": func(d time.Duration) time.Duration { return d * 3 / 4 },
		"max": func(d time.Duration) time.Duration { return d },
	} {
		t.Run(name, func(t *testing.T) {
			p := p
			p.Jitter = jitter
			var elapsed time.Duration
			attempts := 1 // the first attempt, at 0s
			for attempts < max(p.MaxAttempts, 1) {
				delay, ok := p.NextDelay(attempts, elapsed)
				if !ok {
					break
				}
				elapsed += delay
				attempts++
			}
			if elapsed != p.Window {
				t.Errorf("last attempt starts at %s, want the window boundary %s (attempts=%d; the attempt cap must not cut it off)",
					elapsed, p.Window, attempts)
			}
			if attempts >= p.MaxAttempts {
				t.Errorf("used all %d attempts; MaxAttempts, not the window, ended the retries", p.MaxAttempts)
			}
			if elapsed < recoversAt {
				t.Errorf("retries end at %s, want an endpoint recovering at %s to be retried afterwards", elapsed, recoversAt)
			}
		})
	}
}

// cloudflareErrorPage is an excerpt of the error page Cloudflare serves in
// front of a Worker that threw (#10471): the code and Ray ID come well
// after the first 200 bytes of markup.
const cloudflareErrorPage = `<!DOCTYPE html>
<!--[if lt IE 7]> <html class="no-js ie6 oldie" lang="en-US"> <![endif]-->
<!--[if IE 7]>    <html class="no-js ie7 oldie" lang="en-US"> <![endif]-->
<head>
<title>Worker threw exception | mint-preview.example.workers.dev | Cloudflare</title>
<meta charset="UTF-8" />
</head>
<body>
<h1 class="inline-block md:block mr-2 md:mb-2 font-light text-60 md:text-3xl text-black-dark leading-tight">
  <span data-translate="error">Error</span>
  <span class="cf-error-code">1101</span>
</h1>
<span class="cf-footer-item sm:block sm:mb-1">Cloudflare Ray ID: <strong class="font-semibold">8f1c2a3b4d5e6f70</strong></span>
</body>
</html>`

func TestDescribeErrorBody(t *testing.T) {
	html := http.Header{"Content-Type": {"text/html; charset=UTF-8"}}
	for _, tc := range []struct {
		name   string
		header http.Header
		body   string
		want   string
	}{
		{name: "cloudflare page, ray from header", body: cloudflareErrorPage,
			header: http.Header{"Content-Type": {"text/html; charset=UTF-8"}, "Cf-Ray": {"8f1c2a3b4d5e6f70-IAD"}},
			want:   "HTML error page (Cloudflare Error 1101, Ray ID 8f1c2a3b4d5e6f70-IAD)"},
		{name: "cloudflare page, ray from body", header: html, body: cloudflareErrorPage,
			want: "HTML error page (Cloudflare Error 1101, Ray ID 8f1c2a3b4d5e6f70)"},
		{name: "detected by body without content type", header: http.Header{}, body: "\n  " + cloudflareErrorPage,
			want: "HTML error page (Cloudflare Error 1101, Ray ID 8f1c2a3b4d5e6f70)"},
		{name: "unsafe cf-ray header falls back to the body", body: cloudflareErrorPage,
			header: http.Header{"Content-Type": {"text/html"}, "Cf-Ray": {"bad value\x1b"}},
			want:   "HTML error page (Cloudflare Error 1101, Ray ID 8f1c2a3b4d5e6f70)"},
		{name: "text error code inside the page", header: html, body: "<html><body>error code: 1102</body></html>",
			want: "HTML error page (Cloudflare Error 1102)"},
		{name: "header form error code", header: html, body: "<html><h1>Error 1101 Ray ID: 8f1c2a3b4d5e6f70</h1></html>",
			want: "HTML error page (Cloudflare Error 1101, Ray ID 8f1c2a3b4d5e6f70)"},
		{name: "bare error number is no code", header: html, body: "<html><body>Error 500</body></html>",
			want: "HTML error page (no Cloudflare error code or Ray ID): <html><body>Error 500</body></html>"},
		{name: "text/plain error code is not a page", header: http.Header{"Content-Type": {"text/plain"}}, body: "error code: 1101",
			want: "error code: 1101"},
		{name: "host error code label", header: html, body: `<html><span class="code-label">Error code 522</span></html>`,
			want: "HTML error page (Cloudflare Error 522)"},
		{name: "no code, ray header", body: "<html><body>oops</body></html>",
			header: http.Header{"Content-Type": {"text/html"}, "Cf-Ray": {"8f1c2a3b4d5e6f70-IAD"}},
			want:   "HTML error page (no Cloudflare error code, Ray ID 8f1c2a3b4d5e6f70-IAD): <html><body>oops</body></html>"},
		{name: "no code or ray", header: html, body: "<html><body>oops</body></html>",
			want: "HTML error page (no Cloudflare error code or Ray ID): <html><body>oops</body></html>"},
		{name: "json body", header: http.Header{"Content-Type": {"application/json"}}, body: `{"error":"internal error"}`,
			want: `{"error":"internal error"}`},
		{name: "plain text body", header: http.Header{}, body: strings.Repeat("x", 250),
			want: strings.Repeat("x", 200) + "..."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := describeErrorBody(tc.header, []byte(tc.body)); got != tc.want {
				t.Errorf("describeErrorBody() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestQueryStatus_CloudflareHTML5xx(t *testing.T) {
	var calls atomic.Int32
	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		w.Header().Set("Cf-Ray", "8f1c2a3b4d5e6f70-IAD")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, cloudflareErrorPage)
	}))
	defer statusServer.Close()

	origEnv := envLookup
	envLookup = func(string) string { return "" }
	defer func() { envLookup = origEnv }()

	_, _, err := QueryStatus(context.Background(), StatusRequest{MintURL: statusServer.URL},
		func() (string, error) { return "ghp-test", nil })
	if err == nil {
		t.Fatal("expected error on HTTP 500")
	}
	want := "status endpoint returned HTTP 500: HTML error page (Cloudflare Error 1101, Ray ID 8f1c2a3b4d5e6f70-IAD)"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want to contain %q", err.Error(), want)
	}
	if strings.Contains(err.Error(), "<!DOCTYPE") {
		t.Errorf("error = %q, want no markup", err.Error())
	}
	if got := calls.Load(); got != 3 {
		t.Errorf("status endpoint called %d times, want 3 (5xx is retried)", got)
	}
}

func TestQueryStatus_NonOKHTMLIsSummarized(t *testing.T) {
	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<html><body>error code: 1020</body></html>")
	}))
	defer statusServer.Close()

	origEnv := envLookup
	envLookup = func(string) string { return "" }
	defer func() { envLookup = origEnv }()

	_, _, err := QueryStatus(context.Background(), StatusRequest{MintURL: statusServer.URL},
		func() (string, error) { return "ghp-test", nil })
	want := "status endpoint returned HTTP 403: HTML error page (Cloudflare Error 1020)"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want to contain %q", err, want)
	}
}
