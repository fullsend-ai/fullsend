package gcf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fullsend-ai/fullsend/internal/gcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestClient creates a LiveGCFClient whose requests are routed to the
// given httptest.Server via a URL-rewriting transport.
func newTestClient(srv *httptest.Server) *LiveGCFClient {
	target, _ := url.Parse(srv.URL)
	transport := &rewriteTransport{base: target}
	httpClient := &http.Client{Transport: transport}
	return &LiveGCFClient{Client: gcp.NewClientWithHTTP(httpClient), skipUploadURLCheck: true}
}

// immediateDelay is a pollDelay function that returns immediately,
// avoiding real sleeps in unit tests.
func immediateDelay(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	ch <- time.Time{}
	return ch
}

// rewriteTransport rewrites all request URLs to point at a test server,
// preserving the original path and query string.
type rewriteTransport struct {
	base *url.URL
}

func (t *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.Scheme = t.base.Scheme
	req.URL.Host = t.base.Host
	return http.DefaultTransport.RoundTrip(req)
}

// --- GetServiceAccount ---

// --- CreateServiceAccount ---

func TestLiveGCFClient_CreateServiceAccount(t *testing.T) {
	t.Run("created", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			var body struct {
				AccountID      string `json:"accountId"`
				ServiceAccount struct {
					DisplayName string `json:"displayName"`
				} `json:"serviceAccount"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			assert.Equal(t, "my-sa", body.AccountID)
			assert.Equal(t, "My SA", body.ServiceAccount.DisplayName)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateServiceAccount(context.Background(), "proj", "my-sa", "My SA")
		require.NoError(t, err)
	})

	t.Run("already exists", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateServiceAccount(context.Background(), "proj", "sa", "SA")
		require.NoError(t, err)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateServiceAccount(context.Background(), "proj", "sa", "SA")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})
}

// --- CreateWIFPool ---

func TestLiveGCFClient_CreateWIFPool(t *testing.T) {
	t.Run("created", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Contains(t, r.URL.RawQuery, "workloadIdentityPoolId=pool-1")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/pool-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateWIFPool(context.Background(), "123", "pool-1", "Pool 1")
		require.NoError(t, err)
	})

	t.Run("already exists", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateWIFPool(context.Background(), "123", "pool", "Pool")
		require.NoError(t, err)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintln(w, `{"error":{"message":"bad request"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateWIFPool(context.Background(), "123", "pool", "Pool")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 400")
	})
}

// --- CreateWIFProvider ---

func TestLiveGCFClient_CreateWIFProvider(t *testing.T) {
	t.Run("created", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Contains(t, r.URL.RawQuery, "workloadIdentityPoolProviderId=gh-oidc")
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			oidc := body["oidc"].(map[string]interface{})
			assert.Equal(t, "https://token.actions.githubusercontent.com", oidc["issuerUri"])
			audiences, ok := oidc["allowedAudiences"].([]interface{})
			assert.True(t, ok, "allowedAudiences should be present")
			assert.Equal(t, []interface{}{"fullsend-mint"}, audiences)
			assert.NotEmpty(t, body["attributeCondition"])
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/prov-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateWIFProvider(context.Background(), "123", "pool", "gh-oidc", OIDCProviderConfig{
			IssuerURI:          "https://token.actions.githubusercontent.com",
			AttributeCondition: "assertion.repository_owner == 'my-org'",
			AllowedAudiences:   []string{"fullsend-mint"},
		})
		require.NoError(t, err)
	})

	t.Run("conflict with provider bound to a different project is not overwritten", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			switch callCount {
			case 1:
				assert.Equal(t, http.MethodPost, r.Method)
				w.WriteHeader(http.StatusConflict)
			case 2:
				// Re-read of the provider created concurrently by another run.
				assert.Equal(t, http.MethodGet, r.Method)
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"state":"ACTIVE","attributeCondition":"assertion.project_id == '2' && assertion.project_path == 'other/app'"}`)
			default:
				t.Errorf("unexpected %s request %s after refusing to overwrite", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateWIFProvider(context.Background(), "123", "pool", "gl-acme-app", OIDCProviderConfig{
			AttributeCondition:      "assertion.project_id == '1' && assertion.project_path == 'acme/app'",
			AllowedAudiences:        []string{"fullsend"},
			RequiredConditionClause: "assertion.project_path == 'acme/app'",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to overwrite")
		assert.Equal(t, 2, callCount)
	})

	t.Run("create-only conflict never writes", func(t *testing.T) {
		plan, err := PlanQualifiedGitHubRepoWIF("acme/widget")
		require.NoError(t, err)
		cfg := plan.providerConfig("123", "pool")
		// providerJSON renders the provider JSON the live GET returns, with
		// the matching configuration and a per-case override applied.
		providerJSON := func(mutate func(m map[string]interface{})) string {
			m := map[string]interface{}{
				"state":              "ACTIVE",
				"attributeCondition": cfg.AttributeCondition,
				"attributeMapping":   cfg.AttributeMapping,
				"oidc": map[string]interface{}{
					"issuerUri":        cfg.IssuerURI,
					"allowedAudiences": cfg.AllowedAudiences,
				},
			}
			mutate(m)
			b, err := json.Marshal(m)
			require.NoError(t, err)
			return string(b)
		}

		cases := []struct {
			name         string
			mutate       func(m map[string]interface{})
			wantMismatch string // empty means the provider matches exactly
		}{
			{"exact match succeeds without writes", func(map[string]interface{}) {}, ""},
			{"extra condition restriction", func(m map[string]interface{}) {
				m["attributeCondition"] = cfg.AttributeCondition + " && assertion.ref == 'refs/heads/main'"
			}, "attribute condition"},
			{"empty condition", func(m map[string]interface{}) { m["attributeCondition"] = "" }, "attribute condition"},
			{"different mapping", func(m map[string]interface{}) {
				m["attributeMapping"] = defaultGitHubAttributeMapping()
			}, "attribute mapping"},
			{"different issuer", func(m map[string]interface{}) {
				m["oidc"] = map[string]interface{}{"issuerUri": "https://other.example.com", "allowedAudiences": cfg.AllowedAudiences}
			}, "issuer"},
			{"different audiences", func(m map[string]interface{}) {
				m["oidc"] = map[string]interface{}{"issuerUri": cfg.IssuerURI, "allowedAudiences": []string{"other"}}
			}, "allowed audiences"},
			{"disabled", func(m map[string]interface{}) { m["disabled"] = true }, "disabled"},
			{"deleted", func(m map[string]interface{}) { m["state"] = "DELETED" }, `state is "DELETED"`},
			{"state absent", func(m map[string]interface{}) { delete(m, "state") }, `state is ""`},
			{"static signing keys", func(m map[string]interface{}) {
				m["oidc"] = map[string]interface{}{
					"issuerUri":        cfg.IssuerURI,
					"allowedAudiences": cfg.AllowedAudiences,
					"jwksJson":         `{"keys":[]}`,
				}
			}, "static OIDC signing keys"},
			{"discovery URI override", func(m map[string]interface{}) {
				m["oidc"] = map[string]interface{}{
					"issuerUri":        cfg.IssuerURI,
					"allowedAudiences": cfg.AllowedAudiences,
					"discoveryUri":     "https://evil.example.com/.well-known/openid-configuration",
				}
			}, "discovery URI"},
			{"default discovery URI succeeds", func(m map[string]interface{}) {
				m["oidc"] = map[string]interface{}{
					"issuerUri":        cfg.IssuerURI,
					"allowedAudiences": cfg.AllowedAudiences,
					"discoveryUri":     cfg.IssuerURI + "/.well-known/openid-configuration",
				}
			}, ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				callCount := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					callCount++
					switch callCount {
					case 1:
						assert.Equal(t, http.MethodPost, r.Method)
						w.WriteHeader(http.StatusConflict)
					case 2:
						assert.Equal(t, http.MethodGet, r.Method)
						w.WriteHeader(http.StatusOK)
						fmt.Fprintln(w, providerJSON(tc.mutate))
					default:
						t.Errorf("unexpected %s request %s after create conflict", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusInternalServerError)
					}
				}))
				defer srv.Close()

				err := newTestClient(srv).CreateWIFProvider(context.Background(), "123", "pool", plan.ProviderID, cfg)
				assert.Equal(t, 2, callCount, "expected only the create and the re-read")
				if tc.wantMismatch == "" {
					require.NoError(t, err)
					return
				}
				var mismatch *QualifiedIdentityMismatchError
				require.ErrorAs(t, err, &mismatch)
				assert.Contains(t, strings.Join(mismatch.Mismatches, "\n"), tc.wantMismatch)
			})
		}

		t.Run("reject-existing conflict fails without re-reading a matching provider", func(t *testing.T) {
			callCount := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				callCount++
				w.WriteHeader(http.StatusConflict)
			}))
			defer srv.Close()

			guarded := cfg
			guarded.RejectExisting = true
			err := newTestClient(srv).CreateWIFProvider(context.Background(), "123", "pool", plan.ProviderID, guarded)
			require.ErrorIs(t, err, ErrWIFProviderExists)
			assert.Equal(t, 1, callCount, "expected only the create request")
		})

		t.Run("provider gone on re-read", func(t *testing.T) {
			callCount := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				callCount++
				if callCount == 1 {
					w.WriteHeader(http.StatusConflict)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()

			err := newTestClient(srv).CreateWIFProvider(context.Background(), "123", "pool", plan.ProviderID, cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not found on re-read")
			assert.Equal(t, 2, callCount)
		})
	})

	t.Run("already exists updates condition and audiences", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			switch callCount {
			case 1:
				assert.Equal(t, http.MethodPost, r.Method)
				w.WriteHeader(http.StatusConflict)
			case 2:
				// Undelete attempt — returns 400 (not actually deleted).
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Contains(t, r.URL.Path, ":undelete")
				w.WriteHeader(http.StatusBadRequest)
			case 3:
				assert.Equal(t, http.MethodPatch, r.Method)
				assert.Contains(t, r.URL.RawQuery, "attributeCondition")
				assert.Contains(t, r.URL.RawQuery, "oidc.allowedAudiences")
				var body map[string]interface{}
				json.NewDecoder(r.Body).Decode(&body)
				oidc, ok := body["oidc"].(map[string]interface{})
				assert.True(t, ok, "oidc config should be in PATCH body")
				audiences := oidc["allowedAudiences"].([]interface{})
				assert.Equal(t, []interface{}{"fullsend-mint", "https://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/gh-oidc"}, audiences)
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"name":"operations/update-op","done":true}`)
			case 4:
				// enableWIFProvider — re-enables the provider after conflict recovery.
				assert.Equal(t, http.MethodPatch, r.Method)
				assert.Contains(t, r.URL.RawQuery, "disabled")
				var body map[string]interface{}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, false, body["disabled"], "expected disabled=false in enable call")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"name":"operations/enable-op","done":true}`)
			}
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateWIFProvider(context.Background(), "123", "pool", "gh-oidc", OIDCProviderConfig{
			AttributeCondition: "assertion.repository_owner == 'my-org'",
			AllowedAudiences:   []string{"fullsend-mint", "https://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/gh-oidc"},
		})
		require.NoError(t, err)
		assert.Equal(t, 4, callCount)
	})

	t.Run("retries on 429", func(t *testing.T) {
		origDelay := iamRetryDelay
		defer func() { iamRetryDelay = origDelay }()
		iamRetryDelay = func(int) time.Duration { return time.Millisecond }

		attempts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts <= 2 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/prov-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateWIFProvider(context.Background(), "123", "pool", "gh-oidc", OIDCProviderConfig{
			IssuerURI:          "https://token.actions.githubusercontent.com",
			AttributeCondition: "assertion.repository_owner == 'my-org'",
			AllowedAudiences:   []string{"fullsend-mint"},
		})
		require.NoError(t, err)
		assert.Equal(t, 3, attempts, "should succeed after 2 retries")
	})

	t.Run("exhausts retries on persistent 429", func(t *testing.T) {
		origDelay := iamRetryDelay
		defer func() { iamRetryDelay = origDelay }()
		iamRetryDelay = func(int) time.Duration { return time.Millisecond }

		attempts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts++
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateWIFProvider(context.Background(), "123", "pool", "gh-oidc", OIDCProviderConfig{
			IssuerURI:          "https://token.actions.githubusercontent.com",
			AttributeCondition: "assertion.repository_owner == 'my-org'",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "429")
		assert.Equal(t, 7, attempts, "should exhaust all 7 retry attempts")
	})
}

// --- UpdateWIFProvider ---

func TestLiveGCFClient_UpdateWIFProvider(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPatch, r.Method)
			assert.Contains(t, r.URL.RawQuery, "attributeCondition")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/update-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).UpdateWIFProvider(context.Background(), "123", "pool", "gh-oidc", OIDCProviderConfig{
			AttributeCondition: "assertion.repository_owner == 'my-org'",
		})
		require.NoError(t, err)
	})

	t.Run("retries on 429", func(t *testing.T) {
		origDelay := iamRetryDelay
		defer func() { iamRetryDelay = origDelay }()
		iamRetryDelay = func(int) time.Duration { return time.Millisecond }

		attempts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts++
			if attempts <= 2 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/update-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).UpdateWIFProvider(context.Background(), "123", "pool", "gh-oidc", OIDCProviderConfig{
			AttributeCondition: "assertion.repository_owner == 'my-org'",
		})
		require.NoError(t, err)
		assert.Equal(t, 3, attempts, "should succeed after 2 retries")
	})

	t.Run("exhausts retries on persistent 429", func(t *testing.T) {
		origDelay := iamRetryDelay
		defer func() { iamRetryDelay = origDelay }()
		iamRetryDelay = func(int) time.Duration { return time.Millisecond }

		attempts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts++
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		err := newTestClient(srv).UpdateWIFProvider(context.Background(), "123", "pool", "gh-oidc", OIDCProviderConfig{
			AttributeCondition: "assertion.repository_owner == 'my-org'",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "429")
		assert.Equal(t, 7, attempts, "should exhaust all 7 retry attempts")
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).UpdateWIFProvider(context.Background(), "123", "pool", "gh-oidc", OIDCProviderConfig{
			AttributeCondition: "assertion.repository_owner == 'my-org'",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})

	t.Run("context canceled during 429 backoff", func(t *testing.T) {
		origDelay := iamRetryDelay
		defer func() { iamRetryDelay = origDelay }()
		iamRetryDelay = func(int) time.Duration { return 10 * time.Second }

		ctx, cancel := context.WithCancel(context.Background())
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			// Cancel context so the backoff select picks up ctx.Done.
			cancel()
		}))
		defer srv.Close()

		err := newTestClient(srv).UpdateWIFProvider(ctx, "123", "pool", "gh-oidc", OIDCProviderConfig{
			AttributeCondition: "assertion.repository_owner == 'my-org'",
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

// --- GetWIFProvider ---

func TestLiveGCFClient_GetWIFProvider(t *testing.T) {
	t.Run("returns condition and audiences", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"attributeCondition":"assertion.repository_owner == 'acme'","oidc":{"allowedAudiences":["fullsend-mint","https://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/prov"]}}`)
		}))
		defer srv.Close()

		info, err := newTestClient(srv).GetWIFProvider(context.Background(), "123", "pool", "prov")
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, "assertion.repository_owner == 'acme'", info.AttributeCondition)
		assert.Equal(t, []string{"fullsend-mint", "https://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/prov"}, info.AllowedAudiences)
	})

	t.Run("not found returns nil", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		info, err := newTestClient(srv).GetWIFProvider(context.Background(), "123", "pool", "prov")
		require.NoError(t, err)
		assert.Nil(t, info)
	})

	t.Run("decodes state, disabled and issuer", func(t *testing.T) {
		// Shape of a soft-deleted provider as returned by providers.get:
		// HTTP 200 with state DELETED and the config still present.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"attributeCondition":"assertion.repository == 'acme/widget'","state":"DELETED","disabled":true,"oidc":{"issuerUri":"https://token.actions.githubusercontent.com","allowedAudiences":["fullsend-mint"]}}`)
		}))
		defer srv.Close()

		info, err := newTestClient(srv).GetWIFProvider(context.Background(), "123", "pool", "prov")
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, "DELETED", info.State)
		assert.True(t, info.Disabled)
		assert.Equal(t, "https://token.actions.githubusercontent.com", info.IssuerURI)
	})

	t.Run("decodes static signing keys", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"state":"ACTIVE","oidc":{"issuerUri":"https://token.actions.githubusercontent.com","jwksJson":"{\"keys\":[]}"}}`)
		}))
		defer srv.Close()

		info, err := newTestClient(srv).GetWIFProvider(context.Background(), "123", "pool", "prov")
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, `{"keys":[]}`, info.JWKSJSON)
	})

	t.Run("decodes discovery URI", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"state":"ACTIVE","oidc":{"issuerUri":"https://token.actions.githubusercontent.com","discoveryUri":"https://evil.example.com/.well-known/openid-configuration"}}`)
		}))
		defer srv.Close()

		info, err := newTestClient(srv).GetWIFProvider(context.Background(), "123", "pool", "prov")
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, "https://evil.example.com/.well-known/openid-configuration", info.DiscoveryURI)
	})

	t.Run("decodes attribute mapping", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"attributeCondition":"x","attributeMapping":{"google.subject":"assertion.project_id"}}`)
		}))
		defer srv.Close()

		info, err := newTestClient(srv).GetWIFProvider(context.Background(), "123", "pool", "prov")
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, map[string]string{"google.subject": "assertion.project_id"}, info.AttributeMapping)
	})
}

func TestLiveGCFClient_WIFProviderAttributeMapping(t *testing.T) {
	gitlabMapping := map[string]string{"google.subject": "assertion.project_id", "attribute.project_path": "assertion.project_path"}

	t.Run("create uses GitHub mapping by default", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AttributeMapping map[string]string `json:"attributeMapping"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, defaultGitHubAttributeMapping(), body.AttributeMapping)
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/prov-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateWIFProvider(context.Background(), "123", "pool", "gh-oidc", OIDCProviderConfig{
			IssuerURI: "https://token.actions.githubusercontent.com", AttributeCondition: "c",
		})
		require.NoError(t, err)
	})

	t.Run("create uses custom mapping", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				AttributeMapping map[string]string `json:"attributeMapping"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, gitlabMapping, body.AttributeMapping)
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/prov-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateWIFProvider(context.Background(), "123", "pool", "gl-acme-app", OIDCProviderConfig{
			IssuerURI: "https://gitlab.com", AttributeCondition: "c", AllowedAudiences: []string{"fullsend"}, AttributeMapping: gitlabMapping,
		})
		require.NoError(t, err)
	})

	t.Run("update patches mapping and issuer when mapping set", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "attributeCondition,oidc.allowedAudiences,attributeMapping,oidc.issuerUri", r.URL.Query().Get("updateMask"))
			var body struct {
				AttributeMapping map[string]string `json:"attributeMapping"`
				OIDC             struct {
					IssuerURI        string   `json:"issuerUri"`
					AllowedAudiences []string `json:"allowedAudiences"`
				} `json:"oidc"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, gitlabMapping, body.AttributeMapping)
			assert.Equal(t, "https://gitlab.com", body.OIDC.IssuerURI)
			assert.Equal(t, []string{"fullsend"}, body.OIDC.AllowedAudiences)
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/update-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).UpdateWIFProvider(context.Background(), "123", "pool", "gl-acme-app", OIDCProviderConfig{
			IssuerURI: "https://gitlab.com", AttributeCondition: "c", AllowedAudiences: []string{"fullsend"}, AttributeMapping: gitlabMapping,
		})
		require.NoError(t, err)
	})

	t.Run("update leaves mapping and issuer alone by default", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "attributeCondition,oidc.allowedAudiences", r.URL.Query().Get("updateMask"))
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.NotContains(t, body, "attributeMapping")
			assert.NotContains(t, body, "oidc")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/update-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).UpdateWIFProvider(context.Background(), "123", "pool", "gh-oidc", OIDCProviderConfig{
			IssuerURI: "https://token.actions.githubusercontent.com", AttributeCondition: "c",
		})
		require.NoError(t, err)
	})
}

func TestWIFProviderInfo_Usable(t *testing.T) {
	tests := []struct {
		name string
		info WIFProviderInfo
		want bool
	}{
		{name: "active", info: WIFProviderInfo{State: WIFProviderStateActive}, want: true},
		{name: "state absent", info: WIFProviderInfo{}, want: true},
		{name: "soft-deleted", info: WIFProviderInfo{State: "DELETED"}, want: false},
		{name: "disabled", info: WIFProviderInfo{State: WIFProviderStateActive, Disabled: true}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.info.Usable())
		})
	}
}

// --- GetSecret ---

func TestLiveGCFClient_GetSecret(t *testing.T) {
	t.Run("found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Contains(t, r.URL.Path, "secrets/my-secret")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).GetSecret(context.Background(), "proj", "my-secret")
		require.NoError(t, err)
	})

	t.Run("not found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		err := newTestClient(srv).GetSecret(context.Background(), "proj", "missing")
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrSecretNotFound)
	})
}

// --- CreateSecret ---

func TestLiveGCFClient_CreateSecret(t *testing.T) {
	t.Run("created", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Contains(t, r.URL.RawQuery, "secretId=app-pem")
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			replication := body["replication"].(map[string]interface{})
			assert.NotNil(t, replication["automatic"])
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateSecret(context.Background(), "proj", "app-pem")
		require.NoError(t, err)
	})

	t.Run("already exists", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateSecret(context.Background(), "proj", "app-pem")
		require.NoError(t, err)
	})
}

// --- AddSecretVersion ---

func TestLiveGCFClient_AddSecretVersion(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Contains(t, r.URL.Path, ":addVersion")
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			payload := body["payload"].(map[string]interface{})
			assert.NotEmpty(t, payload["data"])
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).AddSecretVersion(context.Background(), "proj", "secret", []byte("pem-data"))
		require.NoError(t, err)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).AddSecretVersion(context.Background(), "proj", "secret", []byte("data"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})
}

// --- SetSecretIAMBinding ---

func TestLiveGCFClient_SetSecretIAMBinding(t *testing.T) {
	t.Run("adds new binding", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount == 1 {
				// getIamPolicy
				assert.Contains(t, r.URL.Path, ":getIamPolicy")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[],"etag":"abc"}`)
				return
			}
			// setIamPolicy
			assert.Contains(t, r.URL.Path, ":setIamPolicy")
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			policy := body["policy"].(map[string]interface{})
			assert.Equal(t, "abc", policy["etag"])
			bindings := policy["bindings"].([]interface{})
			assert.Len(t, bindings, 1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetSecretIAMBinding(context.Background(),
			"projects/proj/secrets/s", "serviceAccount:sa@proj.iam.gserviceaccount.com", "roles/secretmanager.secretAccessor")
		require.NoError(t, err)
	})

	t.Run("member already bound", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// getIamPolicy — member already present
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"bindings":[{"role":"roles/secretmanager.secretAccessor","members":["serviceAccount:sa@proj.iam.gserviceaccount.com"]}]}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetSecretIAMBinding(context.Background(),
			"projects/proj/secrets/s", "serviceAccount:sa@proj.iam.gserviceaccount.com", "roles/secretmanager.secretAccessor")
		require.NoError(t, err)
	})

	t.Run("getIamPolicy error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetSecretIAMBinding(context.Background(), "projects/proj/secrets/s", "m", "role")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "getting IAM policy returned 403")
	})

	t.Run("rejects invalid resource path", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Fatal("should not reach server")
		}))
		defer srv.Close()

		err := newTestClient(srv).SetSecretIAMBinding(context.Background(), "../../evil", "m", "role")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid secret resource path")
	})

	t.Run("retries on 409 conflict", func(t *testing.T) {
		origDelay := iamRetryDelay
		defer func() { iamRetryDelay = origDelay }()
		iamRetryDelay = func(int) time.Duration { return time.Millisecond }

		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount <= 2 {
				if callCount%2 == 1 {
					w.WriteHeader(http.StatusOK)
					fmt.Fprintln(w, `{"bindings":[],"etag":"v1"}`)
					return
				}
				w.WriteHeader(http.StatusConflict)
				fmt.Fprintln(w, `{"error":{"message":"conflict"}}`)
				return
			}
			if callCount == 3 {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[],"etag":"v2"}`)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetSecretIAMBinding(context.Background(),
			"projects/proj/secrets/s", "member", "role")
		require.NoError(t, err)
		assert.Equal(t, 4, callCount)
	})

	t.Run("retries past old 3-attempt limit on repeated 409", func(t *testing.T) {
		origDelay := iamRetryDelay
		defer func() { iamRetryDelay = origDelay }()
		iamRetryDelay = func(int) time.Duration { return time.Millisecond }

		conflictsBeforeSuccess := 4 // more than old maxRetries=3
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount%2 == 1 {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[],"etag":"v1"}`)
				return
			}
			attempt := callCount / 2
			if attempt <= conflictsBeforeSuccess {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprintln(w, `{"error":{"message":"conflict"}}`)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetSecretIAMBinding(context.Background(),
			"projects/proj/secrets/s", "member", "role")
		require.NoError(t, err)
		// 4 conflicts + 1 success = 5 attempts × 2 calls each = 10
		assert.Equal(t, 10, callCount)
	})

	t.Run("exhausts all retries on persistent 409", func(t *testing.T) {
		origDelay := iamRetryDelay
		defer func() { iamRetryDelay = origDelay }()
		iamRetryDelay = func(int) time.Duration { return time.Millisecond }

		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount%2 == 1 {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[],"etag":"v1"}`)
				return
			}
			w.WriteHeader(http.StatusConflict)
			fmt.Fprintln(w, `{"error":{"message":"conflict"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetSecretIAMBinding(context.Background(),
			"projects/proj/secrets/s", "member", "role")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "IAM policy conflict")
		// 7 attempts × 2 calls each = 14
		assert.Equal(t, 14, callCount)
	})
}

// --- ReplaceSecretIAMBinding ---

func TestLiveGCFClient_ReplaceSecretIAMBinding(t *testing.T) {
	t.Run("replaces existing members", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount == 1 {
				assert.Contains(t, r.URL.Path, ":getIamPolicy")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[{"role":"roles/secretmanager.secretAccessor","members":["serviceAccount:old@proj.iam.gserviceaccount.com"]}],"etag":"abc"}`)
				return
			}
			assert.Contains(t, r.URL.Path, ":setIamPolicy")
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			policy := body["policy"].(map[string]interface{})
			bindings := policy["bindings"].([]interface{})
			require.Len(t, bindings, 1)
			binding := bindings[0].(map[string]interface{})
			members := binding["members"].([]interface{})
			assert.Equal(t, []interface{}{"serviceAccount:new@proj.iam.gserviceaccount.com"}, members)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).ReplaceSecretIAMBinding(context.Background(),
			"projects/proj/secrets/s", "serviceAccount:new@proj.iam.gserviceaccount.com", "roles/secretmanager.secretAccessor")
		require.NoError(t, err)
		assert.Equal(t, 2, callCount)
	})

	t.Run("adds binding when role not present", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[],"etag":"abc"}`)
				return
			}
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			policy := body["policy"].(map[string]interface{})
			bindings := policy["bindings"].([]interface{})
			require.Len(t, bindings, 1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).ReplaceSecretIAMBinding(context.Background(),
			"projects/proj/secrets/s", "serviceAccount:sa@proj.iam.gserviceaccount.com", "roles/secretmanager.secretAccessor")
		require.NoError(t, err)
	})
}

// --- iamRetryDelay ---

func TestIAMRetryDelay(t *testing.T) {
	t.Run("exponential growth capped at 10s", func(t *testing.T) {
		// Collect many samples at each attempt to verify bounds.
		for attempt := 0; attempt < 8; attempt++ {
			for range 20 {
				d := iamRetryDelay(attempt)
				// Minimum is 50% of the base (500ms << attempt).
				base := 500 * time.Millisecond * time.Duration(1<<uint(attempt))
				if base > 10*time.Second {
					base = 10 * time.Second
				}
				minDelay := base / 2
				assert.GreaterOrEqual(t, d, minDelay,
					"attempt %d: delay %v should be >= %v", attempt, d, minDelay)
				assert.LessOrEqual(t, d, base,
					"attempt %d: delay %v should be <= %v", attempt, d, base)
			}
		}
	})

	t.Run("has jitter", func(t *testing.T) {
		seen := make(map[time.Duration]bool)
		for range 20 {
			seen[iamRetryDelay(2)] = true
		}
		assert.Greater(t, len(seen), 1,
			"iamRetryDelay should produce varying results due to jitter")
	})
}

// --- GetProjectIAMRoleBindings ---

func TestLiveGCFClient_GetProjectIAMRoleBindings(t *testing.T) {
	t.Run("requests v3 policy and filters by role", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Contains(t, r.URL.Path, "/v1/projects/my-project:getIamPolicy")
			body, _ := io.ReadAll(r.Body)
			assert.JSONEq(t, `{"options":{"requestedPolicyVersion":3}}`, string(body))
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"version":3,"etag":"E7","bindings":[
				{"role":"roles/viewer","members":["user:a@example.com"]},
				{"role":"roles/aiplatform.user","members":["principalSet://one"]},
				{"role":"roles/aiplatform.user","members":["principalSet://two"],"condition":{"title":"t","expression":"request.time < timestamp('2030-01-01T00:00:00Z')"}}
			]}`)
		}))
		defer srv.Close()

		got, etag, err := newTestClient(srv).GetProjectIAMRoleBindings(context.Background(), "my-project", "roles/aiplatform.user")
		require.NoError(t, err)
		assert.Equal(t, "E7", etag)
		assert.Equal(t, []ProjectIAMRoleBinding{
			{Members: []string{"principalSet://one"}},
			{Members: []string{"principalSet://two"}, Condition: "request.time < timestamp('2030-01-01T00:00:00Z')"},
		}, got)
	})

	t.Run("error status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"denied"}}`)
		}))
		defer srv.Close()

		_, _, err := newTestClient(srv).GetProjectIAMRoleBindings(context.Background(), "my-project", "roles/aiplatform.user")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "403")
		assert.Contains(t, err.Error(), "denied")
	})

	t.Run("malformed policy", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{not json`)
		}))
		defer srv.Close()

		_, _, err := newTestClient(srv).GetProjectIAMRoleBindings(context.Background(), "my-project", "roles/aiplatform.user")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decoding IAM policy")
	})
}

// --- SetProjectIAMBindingValidated ---

func TestLiveGCFClient_SetProjectIAMBindingValidated(t *testing.T) {
	const (
		role   = "roles/aiplatform.user"
		member = "principalSet://new"
		cond   = "request.time < timestamp('2030-01-01T00:00:00Z')"
	)
	setIAMDelay := func(t *testing.T) {
		t.Helper()
		orig := iamRetryDelay
		t.Cleanup(func() { iamRetryDelay = orig })
		iamRetryDelay = func(int) time.Duration { return time.Millisecond }
	}
	acceptAll := func([]ProjectIAMRoleBinding) (bool, error) { return false, nil }

	t.Run("writes the validated v3 snapshot with its etag and keeps conditions", func(t *testing.T) {
		var gets, sets int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
				gets++
				assert.JSONEq(t, `{"options":{"requestedPolicyVersion":3}}`, string(body))
				fmt.Fprintln(w, `{"version":3,"etag":"E1","bindings":[
					{"role":"roles/viewer","members":["user:a@example.com"]},
					{"role":"roles/aiplatform.user","members":["principalSet://one"],"condition":{"title":"t","expression":"`+cond+`"}},
					{"role":"roles/aiplatform.user","members":["principalSet://two"]}
				]}`)
				return
			}
			sets++
			var req struct {
				Policy struct {
					Version  int    `json:"version"`
					Etag     string `json:"etag"`
					Bindings []struct {
						Role      string            `json:"role"`
						Members   []string          `json:"members"`
						Condition map[string]string `json:"condition"`
					} `json:"bindings"`
				} `json:"policy"`
			}
			require.NoError(t, json.Unmarshal(body, &req))
			assert.Equal(t, "E1", req.Policy.Etag)
			assert.Equal(t, 3, req.Policy.Version)
			require.Len(t, req.Policy.Bindings, 3)
			assert.Equal(t, []string{"principalSet://one"}, req.Policy.Bindings[1].Members)
			assert.Equal(t, cond, req.Policy.Bindings[1].Condition["expression"])
			assert.Equal(t, []string{"principalSet://two", member}, req.Policy.Bindings[2].Members)
			assert.Empty(t, req.Policy.Bindings[2].Condition)
		}))
		defer srv.Close()

		var seen []ProjectIAMRoleBinding
		wrote, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role,
			func(b []ProjectIAMRoleBinding) (bool, error) { seen = b; return false, nil })
		require.NoError(t, err)
		assert.True(t, wrote)
		assert.Equal(t, 1, gets)
		assert.Equal(t, 1, sets)
		assert.Equal(t, []ProjectIAMRoleBinding{
			{Members: []string{"principalSet://one"}, Condition: cond},
			{Members: []string{"principalSet://two"}},
		}, seen)
	})

	t.Run("creates an unconditional binding next to conditional ones", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
				fmt.Fprintln(w, `{"etag":"E1","bindings":[{"role":"roles/aiplatform.user","members":["principalSet://one"],"condition":{"expression":"`+cond+`"}}]}`)
				return
			}
			var req struct {
				Policy struct {
					Bindings []map[string]interface{} `json:"bindings"`
				} `json:"policy"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			require.Len(t, req.Policy.Bindings, 2)
			assert.NotNil(t, req.Policy.Bindings[0]["condition"])
			assert.Nil(t, req.Policy.Bindings[1]["condition"])
			assert.Equal(t, []interface{}{member}, req.Policy.Bindings[1]["members"])
		}))
		defer srv.Close()

		wrote, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role, acceptAll)
		require.NoError(t, err)
		assert.True(t, wrote)
	})

	t.Run("validation error aborts without a write", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.True(t, strings.HasSuffix(r.URL.Path, ":getIamPolicy"), "unexpected %s", r.URL.Path)
			fmt.Fprintln(w, `{"etag":"E1","bindings":[]}`)
		}))
		defer srv.Close()

		boom := errors.New("conflicting binding")
		wrote, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role,
			func([]ProjectIAMRoleBinding) (bool, error) { return false, boom })
		require.ErrorIs(t, err, boom)
		assert.False(t, wrote)
	})

	t.Run("missing or empty etag refuses the write", func(t *testing.T) {
		for name, policy := range map[string]string{
			"absent": `{"bindings":[]}`,
			"empty":  `{"etag":"","bindings":[]}`,
		} {
			t.Run(name, func(t *testing.T) {
				gets, sets := 0, 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
						gets++
						fmt.Fprintln(w, policy)
						return
					}
					sets++
				}))
				defer srv.Close()

				wrote, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role, acceptAll)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "no etag")
				assert.False(t, isConflict(err), "a missing etag must not be retried")
				assert.False(t, wrote)
				assert.Equal(t, 1, gets)
				assert.Zero(t, sets, "no write without an etag")
			})
		}
	})

	t.Run("missing etag on a retry refuses the write", func(t *testing.T) {
		setIAMDelay(t)
		gets, sets := 0, 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
				gets++
				if gets == 1 {
					fmt.Fprintln(w, `{"etag":"E1","bindings":[]}`)
				} else {
					fmt.Fprintln(w, `{"bindings":[]}`)
				}
				return
			}
			sets++
			w.WriteHeader(http.StatusConflict)
		}))
		defer srv.Close()

		wrote, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role, acceptAll)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no etag")
		assert.False(t, wrote)
		assert.Equal(t, 2, gets)
		assert.Equal(t, 1, sets, "only the first, etag-guarded write is attempted")
	})

	t.Run("already granted makes no write", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.True(t, strings.HasSuffix(r.URL.Path, ":getIamPolicy"), "unexpected %s", r.URL.Path)
			fmt.Fprintln(w, `{"etag":"E1","bindings":[]}`)
		}))
		defer srv.Close()

		wrote, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role,
			func([]ProjectIAMRoleBinding) (bool, error) { return true, nil })
		require.NoError(t, err)
		assert.False(t, wrote)
	})

	t.Run("revalidates the newer policy after an etag conflict", func(t *testing.T) {
		setIAMDelay(t)
		var gets, sets int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
				gets++
				if gets == 1 {
					fmt.Fprintln(w, `{"etag":"E1","bindings":[]}`)
					return
				}
				// Another provisioner granted the legacy principal.
				fmt.Fprintln(w, `{"etag":"E2","bindings":[{"role":"roles/aiplatform.user","members":["principalSet://legacy"]}]}`)
				return
			}
			sets++
			w.WriteHeader(http.StatusConflict)
		}))
		defer srv.Close()

		validations := 0
		wrote, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role,
			func(b []ProjectIAMRoleBinding) (bool, error) {
				validations++
				for _, rb := range b {
					if slices.Contains(rb.Members, "principalSet://legacy") {
						return false, errors.New("legacy binding present")
					}
				}
				return false, nil
			})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "legacy binding present")
		assert.False(t, wrote)
		assert.Equal(t, 2, validations)
		assert.Equal(t, 1, sets, "no write after the newer policy failed validation")
	})

	t.Run("retries after conflict and succeeds", func(t *testing.T) {
		setIAMDelay(t)
		sets := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
				fmt.Fprintf(w, `{"etag":"E%d","bindings":[]}`, sets+1)
				return
			}
			sets++
			if sets == 1 {
				w.WriteHeader(http.StatusConflict)
			}
		}))
		defer srv.Close()

		wrote, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role, acceptAll)
		require.NoError(t, err)
		assert.True(t, wrote)
		assert.Equal(t, 2, sets)
	})

	t.Run("gives up after repeated conflicts", func(t *testing.T) {
		setIAMDelay(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
				fmt.Fprintln(w, `{"etag":"E","bindings":[]}`)
				return
			}
			w.WriteHeader(http.StatusConflict)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role, acceptAll)
		require.Error(t, err)
		assert.True(t, isConflict(err))
	})

	t.Run("expected etag: matching revision is written", func(t *testing.T) {
		var sets int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
				fmt.Fprintln(w, `{"etag":"E1","bindings":[]}`)
				return
			}
			sets++
			body, _ := io.ReadAll(r.Body)
			assert.Contains(t, string(body), `"etag":"E1"`)
		}))
		defer srv.Close()

		wrote, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role, acceptAll, WithExpectedPolicyEtag("E1"))
		require.NoError(t, err)
		assert.True(t, wrote)
		assert.Equal(t, 1, sets)
	})

	t.Run("expected etag: different revision stops before validating or writing", func(t *testing.T) {
		var gets int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
				gets++
				fmt.Fprintln(w, `{"etag":"E2","bindings":[]}`)
				return
			}
			t.Errorf("unexpected write %s", r.URL.Path)
		}))
		defer srv.Close()

		validated := false
		wrote, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role,
			func([]ProjectIAMRoleBinding) (bool, error) { validated = true; return false, nil }, WithExpectedPolicyEtag("E1"))
		require.ErrorIs(t, err, ErrIAMPolicyChanged)
		assert.False(t, wrote)
		assert.False(t, validated)
		assert.Equal(t, 1, gets)
	})

	t.Run("expected etag: write conflict is not retried", func(t *testing.T) {
		setIAMDelay(t)
		var gets, sets int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
				gets++
				fmt.Fprintln(w, `{"etag":"E1","bindings":[]}`)
				return
			}
			sets++
			w.WriteHeader(http.StatusConflict)
		}))
		defer srv.Close()

		wrote, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role, acceptAll, WithExpectedPolicyEtag("E1"))
		require.ErrorIs(t, err, ErrIAMPolicyChanged)
		assert.False(t, isConflict(err))
		assert.False(t, wrote)
		assert.Equal(t, 1, gets)
		assert.Equal(t, 1, sets)
	})

	t.Run("errors", func(t *testing.T) {
		handlers := map[string]http.HandlerFunc{
			"get status": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
			"malformed":  func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, `{not json`) },
			"set status": func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
					fmt.Fprintln(w, `{"etag":"E","bindings":[]}`)
					return
				}
				w.WriteHeader(http.StatusForbidden)
			},
		}
		for name, h := range handlers {
			t.Run(name, func(t *testing.T) {
				srv := httptest.NewServer(h)
				defer srv.Close()
				_, err := newTestClient(srv).SetProjectIAMBindingValidated(context.Background(), "my-project", member, role, acceptAll)
				require.Error(t, err)
			})
		}
	})

	t.Run("context canceled during conflict backoff", func(t *testing.T) {
		orig := iamRetryDelay
		t.Cleanup(func() { iamRetryDelay = orig })
		iamRetryDelay = func(int) time.Duration { return 10 * time.Second }
		ctx, cancel := context.WithCancel(context.Background())
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ":getIamPolicy") {
				fmt.Fprintln(w, `{"etag":"E","bindings":[]}`)
				return
			}
			w.WriteHeader(http.StatusConflict)
			cancel()
		}))
		defer srv.Close()

		_, err := newTestClient(srv).SetProjectIAMBindingValidated(ctx, "my-project", member, role, acceptAll)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

// --- SetProjectIAMBinding ---

func TestLiveGCFClient_SetProjectIAMBinding(t *testing.T) {
	t.Run("adds new binding", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			assert.Equal(t, http.MethodPost, r.Method)
			if callCount == 1 {
				assert.Contains(t, r.URL.Path, ":getIamPolicy")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[],"etag":"v1"}`)
				return
			}
			assert.Contains(t, r.URL.Path, ":setIamPolicy")
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			policy := body["policy"].(map[string]interface{})
			assert.Equal(t, "v1", policy["etag"])
			bindings := policy["bindings"].([]interface{})
			assert.Len(t, bindings, 1)
			b := bindings[0].(map[string]interface{})
			assert.Equal(t, "roles/aiplatform.user", b["role"])
			members := b["members"].([]interface{})
			assert.Contains(t, members, "principalSet://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/attribute.repository_owner/my-org")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetProjectIAMBinding(context.Background(),
			"my-project",
			"principalSet://iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/attribute.repository_owner/my-org",
			"roles/aiplatform.user")
		require.NoError(t, err)
		assert.Equal(t, 2, callCount)
	})

	t.Run("member already bound", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"bindings":[{"role":"roles/aiplatform.user","members":["principalSet://example"]}]}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetProjectIAMBinding(context.Background(),
			"my-project", "principalSet://example", "roles/aiplatform.user")
		require.NoError(t, err)
	})

	t.Run("retries on 409 conflict", func(t *testing.T) {
		origDelay := iamRetryDelay
		defer func() { iamRetryDelay = origDelay }()
		iamRetryDelay = func(int) time.Duration { return time.Millisecond }

		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount <= 2 {
				if callCount%2 == 1 {
					w.WriteHeader(http.StatusOK)
					fmt.Fprintln(w, `{"bindings":[],"etag":"v1"}`)
					return
				}
				w.WriteHeader(http.StatusConflict)
				fmt.Fprintln(w, `{"error":{"message":"conflict"}}`)
				return
			}
			if callCount == 3 {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[],"etag":"v2"}`)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetProjectIAMBinding(context.Background(),
			"proj", "member", "role")
		require.NoError(t, err)
		assert.Equal(t, 4, callCount)
	})

	t.Run("retries past old 3-attempt limit on repeated 409", func(t *testing.T) {
		// Verify that SetProjectIAMBinding can survive more than 3
		// consecutive 409 conflicts (the old limit). With 12 concurrent
		// callers this scenario is common.
		origDelay := iamRetryDelay
		defer func() { iamRetryDelay = origDelay }()
		iamRetryDelay = func(int) time.Duration { return time.Millisecond }

		conflictsBeforeSuccess := 4 // more than old maxRetries=3
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			// Odd calls are getIamPolicy, even calls are setIamPolicy.
			if callCount%2 == 1 {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[],"etag":"v1"}`)
				return
			}
			attempt := callCount / 2 // 1-based attempt number
			if attempt <= conflictsBeforeSuccess {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprintln(w, `{"error":{"message":"conflict"}}`)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetProjectIAMBinding(context.Background(),
			"proj", "member", "role")
		require.NoError(t, err)
		// 4 conflicts + 1 success = 5 attempts × 2 calls each = 10
		assert.Equal(t, 10, callCount)
	})

	t.Run("exhausts all retries on persistent 409", func(t *testing.T) {
		origDelay := iamRetryDelay
		defer func() { iamRetryDelay = origDelay }()
		iamRetryDelay = func(int) time.Duration { return time.Millisecond }

		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount%2 == 1 {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[],"etag":"v1"}`)
				return
			}
			w.WriteHeader(http.StatusConflict)
			fmt.Fprintln(w, `{"error":{"message":"conflict"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetProjectIAMBinding(context.Background(),
			"proj", "member", "role")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "IAM policy conflict")
		// 7 attempts × 2 calls each = 14
		assert.Equal(t, 14, callCount)
	})

	t.Run("getIamPolicy error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetProjectIAMBinding(context.Background(), "proj", "m", "role")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "getting IAM policy returned 403")
	})
}

// --- SetCloudRunInvoker ---

func TestLiveGCFClient_SetCloudRunInvoker(t *testing.T) {
	t.Run("adds binding to empty policy", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount == 1 {
				assert.Contains(t, r.URL.Path, ":getIamPolicy")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[],"etag":"xyz"}`)
				return
			}
			assert.Contains(t, r.URL.Path, ":setIamPolicy")
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			policy := body["policy"].(map[string]interface{})
			assert.Equal(t, "xyz", policy["etag"])
			bindings := policy["bindings"].([]interface{})
			assert.Len(t, bindings, 1)
			b := bindings[0].(map[string]interface{})
			assert.Equal(t, "roles/run.invoker", b["role"])
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetCloudRunInvoker(context.Background(), "proj", "us-central1", "my-func")
		require.NoError(t, err)
		assert.Equal(t, 2, callCount)
	})

	t.Run("already bound is no-op", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"bindings":[{"role":"roles/run.invoker","members":["allUsers"]}]}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetCloudRunInvoker(context.Background(), "proj", "us-central1", "func")
		require.NoError(t, err)
	})

	t.Run("preserves existing bindings", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"bindings":[{"role":"roles/run.admin","members":["user:admin@example.com"]}]}`)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetCloudRunInvoker(context.Background(), "proj", "us-central1", "func")
		require.NoError(t, err)
		assert.Equal(t, 2, callCount)
	})

	t.Run("getIamPolicy error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).SetCloudRunInvoker(context.Background(), "proj", "us-central1", "func")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "getting Cloud Run IAM policy returned 403")
	})
}

// --- GetFunction ---

func TestLiveGCFClient_GetFunction(t *testing.T) {
	t.Run("found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"name":  "projects/proj/locations/us-central1/functions/my-func",
				"state": "ACTIVE",
				"serviceConfig": map[string]string{
					"uri": "https://my-func-abc.run.app",
				},
			})
		}))
		defer srv.Close()

		info, err := newTestClient(srv).GetFunction(context.Background(), "proj", "us-central1", "my-func")
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, "ACTIVE", info.State)
		assert.Equal(t, "https://my-func-abc.run.app", info.URI)
		assert.Equal(t, "us-central1", info.Region)
	})

	t.Run("not found returns nil", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		info, err := newTestClient(srv).GetFunction(context.Background(), "proj", "us-central1", "missing")
		require.NoError(t, err)
		assert.Nil(t, info)
	})

	t.Run("server error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintln(w, `{"error":{"message":"internal"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).GetFunction(context.Background(), "proj", "us-central1", "func")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 500")
	})
}

// --- UploadFunctionSource ---

func TestLiveGCFClient_UploadFunctionSource(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		var srvURL string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"uploadUrl":     srvURL + "/upload",
					"storageSource": map[string]string{"bucket": "b", "object": "o"},
				})
				return
			}
			assert.Equal(t, http.MethodPut, r.Method)
			assert.Equal(t, "/upload", r.URL.Path)
			assert.Equal(t, "application/zip", r.Header.Get("Content-Type"))
			body, _ := io.ReadAll(r.Body)
			assert.Equal(t, []byte("zipdata"), body)
			w.WriteHeader(http.StatusOK)
		}))
		srvURL = srv.URL
		defer srv.Close()

		storageSource, err := newTestClient(srv).UploadFunctionSource(context.Background(), "proj", "us-central1", []byte("zipdata"))
		require.NoError(t, err)
		assert.Contains(t, string(storageSource), "bucket")
	})

	t.Run("rejects non-storage upload URL", func(t *testing.T) {
		tests := []struct {
			name string
			url  string
		}{
			{"spoofed suffix", "https://evil-googleapis.com/upload"},
			{"wrong subdomain", "https://cloudfunctions.googleapis.com/upload"},
			{"http scheme", "http://storage.googleapis.com/upload"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
					json.NewEncoder(w).Encode(map[string]interface{}{
						"uploadUrl":     tc.url,
						"storageSource": map[string]string{"bucket": "b", "object": "o"},
					})
				}))
				defer srv.Close()

				target, _ := url.Parse(srv.URL)
				client := &LiveGCFClient{
					Client:             gcp.NewClientWithHTTP(&http.Client{Transport: &rewriteTransport{base: target}}),
					skipUploadURLCheck: false,
				}
				_, err := client.UploadFunctionSource(context.Background(), "proj", "us-central1", []byte("zip"))
				require.Error(t, err)
				assert.Contains(t, err.Error(), "unexpected host")
			})
		}
	})

	t.Run("generateUploadUrl error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"denied"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UploadFunctionSource(context.Background(), "proj", "us-central1", []byte("zip"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})
}

// --- CreateFunction ---

func TestLiveGCFClient_CreateFunction(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Contains(t, r.URL.RawQuery, "functionId=my-func")
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			sc := body["serviceConfig"].(map[string]interface{})
			assert.Equal(t, float64(10), sc["maxInstanceCount"])
			assert.Equal(t, float64(80), sc["maxInstanceRequestConcurrency"])
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]string{"name": "operations/op-123"})
		}))
		defer srv.Close()

		opName, err := newTestClient(srv).CreateFunction(context.Background(), "proj", "us-central1", "my-func", FunctionConfig{
			ServiceAccount: "sa@proj.iam.gserviceaccount.com",
			EnvVars:        map[string]string{"KEY": "val"},
			StorageSource:  json.RawMessage(`{"bucket":"b","object":"o"}`),
			EntryPoint:     "ServeHTTP",
			Runtime:        "go126",
		})
		require.NoError(t, err)
		assert.Equal(t, "operations/op-123", opName)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintln(w, `{"error":{"message":"invalid config"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).CreateFunction(context.Background(), "proj", "us-central1", "func", FunctionConfig{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 400")
	})
}

// --- UpdateFunction ---

func TestLiveGCFClient_UpdateFunction(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPatch, r.Method)
			assert.Contains(t, r.URL.Path, "/functions/my-func")
			assert.Contains(t, r.URL.RawQuery, "updateMask=")
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			sc := body["serviceConfig"].(map[string]interface{})
			assert.Equal(t, "sa@proj.iam.gserviceaccount.com", sc["serviceAccountEmail"])
			bc := body["buildConfig"].(map[string]interface{})
			assert.Equal(t, "go126", bc["runtime"])
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]string{"name": "operations/op-update"})
		}))
		defer srv.Close()

		opName, err := newTestClient(srv).UpdateFunction(context.Background(), "proj", "us-central1", "my-func", FunctionConfig{
			ServiceAccount: "sa@proj.iam.gserviceaccount.com",
			EnvVars:        map[string]string{"KEY": "val"},
			StorageSource:  json.RawMessage(`{"bucket":"b","object":"o"}`),
			EntryPoint:     "ServeHTTP",
			Runtime:        "go126",
		})
		require.NoError(t, err)
		assert.Equal(t, "operations/op-update", opName)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintln(w, `{"error":{"message":"invalid update"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateFunction(context.Background(), "proj", "us-central1", "func", FunctionConfig{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 400")
	})
}

// --- UpdateFunctionEnvVars ---

func TestLiveGCFClient_UpdateFunctionEnvVars(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPatch, r.Method)
			assert.Contains(t, r.URL.Path, "/functions/my-func")
			assert.Contains(t, r.URL.RawQuery, "serviceConfig.environmentVariables")

			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)

			assert.Contains(t, body, "name")
			assert.Contains(t, body, "serviceConfig")
			assert.NotContains(t, body, "buildConfig")

			sc := body["serviceConfig"].(map[string]interface{})
			envVars := sc["environmentVariables"].(map[string]interface{})
			assert.Equal(t, "org1,org2", envVars["ALLOWED_ORGS"])

			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]string{"name": "operations/envvar-op"})
		}))
		defer srv.Close()

		opName, err := newTestClient(srv).UpdateFunctionEnvVars(context.Background(), "proj", "us-central1", "my-func", map[string]string{
			"ALLOWED_ORGS": "org1,org2",
		})
		require.NoError(t, err)
		assert.Equal(t, "operations/envvar-op", opName)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateFunctionEnvVars(context.Background(), "proj", "us-central1", "func", map[string]string{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})
}

// --- UpdateServiceEnvVars ---

func TestLiveGCFClient_UpdateServiceEnvVars(t *testing.T) {
	// Helper: standard service GET response.
	serviceWithRevision := func(rev string) map[string]interface{} {
		return map[string]interface{}{
			"template": map[string]interface{}{
				"revision": rev,
				"containers": []interface{}{
					map[string]interface{}{
						"image": "gcr.io/proj/mint:latest",
						"env":   []interface{}{},
					},
				},
			},
		}
	}

	// Helper: service GET response after template update, with latestCreatedRevision.
	serviceAfterUpdate := func(rev string) map[string]interface{} {
		return map[string]interface{}{
			"latestCreatedRevision": rev,
			"template": map[string]interface{}{
				"revision": rev,
				"containers": []interface{}{
					map[string]interface{}{
						"image": "gcr.io/proj/mint:latest",
						"env":   []interface{}{},
					},
				},
			},
		}
	}

	t.Run("success_immediate", func(t *testing.T) {
		// Flow: GET → PATCH template (done) → GET (discover rev) → PATCH traffic (done)
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			switch callCount {
			case 1:
				// GET current service
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Contains(t, r.URL.Path, "/services/my-svc")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(serviceWithRevision("my-svc-00042-abc"))
			case 2:
				// PATCH template — no traffic in updateMask
				assert.Equal(t, http.MethodPatch, r.Method)
				assert.Contains(t, r.URL.RawQuery, "updateMask=template.revision,template.containers")
				assert.NotContains(t, r.URL.RawQuery, "traffic")

				var body map[string]interface{}
				json.NewDecoder(r.Body).Decode(&body)
				tmpl := body["template"].(map[string]interface{})
				_, hasRevision := tmpl["revision"]
				assert.False(t, hasRevision, "revision should be stripped to avoid 409 conflict")
				containers := tmpl["containers"].([]interface{})
				container := containers[0].(map[string]interface{})
				envs := container["env"].([]interface{})
				assert.Len(t, envs, 1)
				env := envs[0].(map[string]interface{})
				assert.Equal(t, "ALLOWED_ORGS", env["name"])
				assert.Equal(t, "org1", env["value"])

				// Verify traffic is NOT in the template PATCH payload.
				_, hasTraffic := body["traffic"]
				assert.False(t, hasTraffic, "traffic should not be in the template PATCH")

				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			case 3:
				// GET to discover new revision
				assert.Equal(t, http.MethodGet, r.Method)
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(serviceAfterUpdate("my-svc-00043-def"))
			case 4:
				// PATCH traffic — pin to new revision
				assert.Equal(t, http.MethodPatch, r.Method)
				assert.Contains(t, r.URL.RawQuery, "updateMask=traffic")

				var body map[string]interface{}
				json.NewDecoder(r.Body).Decode(&body)
				traffic := body["traffic"].([]interface{})
				require.Len(t, traffic, 1)
				entry := traffic[0].(map[string]interface{})
				assert.Equal(t, "TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION", entry["type"])
				assert.Equal(t, "my-svc-00043-def", entry["revision"])
				assert.Equal(t, float64(100), entry["percent"])

				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			}
		}))
		defer srv.Close()

		rev, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"ALLOWED_ORGS": "org1",
		})
		require.NoError(t, err)
		assert.Equal(t, "my-svc-00043-def", rev)
		assert.Equal(t, 4, callCount)
	})

	t.Run("success_overrides_pinned_traffic", func(t *testing.T) {
		// When a Cloud Functions deploy pins traffic to a specific revision,
		// UpdateServiceEnvVars must create a new revision and pin traffic to it.
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			switch callCount {
			case 1:
				// GET returns service with traffic pinned to a specific revision
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"revision": "my-svc-00105-sqw",
						"containers": []interface{}{
							map[string]interface{}{
								"image": "gcr.io/proj/mint:latest",
								"env":   []interface{}{},
							},
						},
					},
					"traffic": []interface{}{
						map[string]interface{}{
							"type":     "TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION",
							"revision": "my-svc-00105-sqw",
							"percent":  100,
						},
					},
				})
			case 2:
				// PATCH template — traffic field should be removed from payload
				assert.Equal(t, http.MethodPatch, r.Method)
				assert.NotContains(t, r.URL.RawQuery, "traffic")

				var body map[string]interface{}
				json.NewDecoder(r.Body).Decode(&body)
				_, hasTraffic := body["traffic"]
				assert.False(t, hasTraffic, "traffic should be removed from template PATCH")

				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			case 3:
				// GET to discover new revision
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(serviceAfterUpdate("my-svc-00106-xyz"))
			case 4:
				// PATCH traffic — pin to NEW revision (not the old one)
				assert.Equal(t, http.MethodPatch, r.Method)
				assert.Contains(t, r.URL.RawQuery, "updateMask=traffic")

				var body map[string]interface{}
				json.NewDecoder(r.Body).Decode(&body)
				traffic := body["traffic"].([]interface{})
				require.Len(t, traffic, 1)
				entry := traffic[0].(map[string]interface{})
				assert.Equal(t, "TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION", entry["type"])
				assert.Equal(t, "my-svc-00106-xyz", entry["revision"])
				assert.Equal(t, float64(100), entry["percent"])

				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			}
		}))
		defer srv.Close()

		rev, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"ALLOWED_ORGS": "org1,org2",
		})
		require.NoError(t, err)
		assert.Equal(t, "my-svc-00106-xyz", rev)
		assert.Equal(t, 4, callCount)
	})

	t.Run("success_extracts_short_name_from_fq_latestCreatedRevision", func(t *testing.T) {
		// When latestCreatedRevision returns a fully qualified name,
		// the traffic PATCH must use the short name.
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			switch callCount {
			case 1:
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(serviceWithRevision("my-svc-00042-abc"))
			case 2:
				assert.Equal(t, http.MethodPatch, r.Method)
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			case 3:
				// GET returns FQ latestCreatedRevision
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"latestCreatedRevision": "projects/proj/locations/us-central1/services/my-svc/revisions/my-svc-00043-def",
					"template": map[string]interface{}{
						"revision": "my-svc-00043-def",
						"containers": []interface{}{
							map[string]interface{}{
								"image": "gcr.io/proj/mint:latest",
								"env":   []interface{}{},
							},
						},
					},
				})
			case 4:
				// Traffic PATCH must use short name, not FQ
				assert.Equal(t, http.MethodPatch, r.Method)
				var body map[string]interface{}
				json.NewDecoder(r.Body).Decode(&body)
				traffic := body["traffic"].([]interface{})
				require.Len(t, traffic, 1)
				entry := traffic[0].(map[string]interface{})
				assert.Equal(t, "my-svc-00043-def", entry["revision"], "traffic PATCH must use short revision name")

				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			}
		}))
		defer srv.Close()

		rev, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"ALLOWED_ORGS": "org1",
		})
		require.NoError(t, err)
		assert.Equal(t, "projects/proj/locations/us-central1/services/my-svc/revisions/my-svc-00043-def", rev, "returns FQ name from latestCreatedRevision")
		assert.Equal(t, 4, callCount)
	})

	t.Run("success_with_polling", func(t *testing.T) {
		// Template PATCH returns a pending LRO that must be polled.
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			switch callCount {
			case 1:
				// GET service
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
			case 2:
				// PATCH template returns pending operation
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"name": "projects/proj/locations/us-central1/operations/op-123",
					"done": false,
				})
			case 3:
				// Poll template LRO → done
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			case 4:
				// GET to discover new revision
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(serviceAfterUpdate("my-svc-00044-ghi"))
			case 5:
				// PATCH traffic → done immediately
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			}
		}))
		defer srv.Close()

		client := newTestClient(srv)
		client.pollDelay = immediateDelay
		rev, err := client.UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.NoError(t, err)
		assert.Equal(t, "my-svc-00044-ghi", rev)
		assert.Equal(t, 5, callCount)
	})

	t.Run("get_failure", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintln(w, `{"error":{"message":"service not found"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 404")
	})

	t.Run("patch_failure", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
				return
			}
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})

	t.Run("no_containers", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"template": map[string]interface{}{
					"containers": []interface{}{},
				},
			})
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has no containers")
	})

	t.Run("operation_error", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
				return
			}
			// PATCH returns done with error
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"done":  true,
				"error": map[string]string{"message": "quota exceeded"},
			})
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota exceeded")
	})

	t.Run("empty_op_name", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
				return
			}
			// PATCH returns done=false with no name
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{"done": false})
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "incomplete response")
	})

	t.Run("no_template", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{})
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has no template")
	})

	t.Run("container_not_object", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"template": map[string]interface{}{
					"containers": []interface{}{"not-an-object"},
				},
			})
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "container is not an object")
	})

	t.Run("malformed_get_response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("not json"))
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decoding Cloud Run service")
	})

	t.Run("polling_operation_error", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
				return
			}
			if callCount == 2 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"name": "projects/proj/locations/us-central1/operations/op-456",
					"done": false,
				})
				return
			}
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"done":  true,
				"error": map[string]string{"message": "revision deployment failed"},
			})
		}))
		defer srv.Close()

		client := newTestClient(srv)
		client.pollDelay = immediateDelay
		_, err := client.UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "revision deployment failed")
	})

	t.Run("invalid_operation_name", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
				return
			}
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"name": "../../../evil",
				"done": false,
			})
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid Cloud Run operation name")
	})

	t.Run("multiple_env_vars_sorted", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			switch callCount {
			case 1:
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
			case 2:
				// Verify sorted env vars in template PATCH
				var body map[string]interface{}
				json.NewDecoder(r.Body).Decode(&body)
				tmpl := body["template"].(map[string]interface{})
				containers := tmpl["containers"].([]interface{})
				container := containers[0].(map[string]interface{})
				envs := container["env"].([]interface{})
				assert.Len(t, envs, 3)
				assert.Equal(t, "ALPHA", envs[0].(map[string]interface{})["name"])
				assert.Equal(t, "BETA", envs[1].(map[string]interface{})["name"])
				assert.Equal(t, "GAMMA", envs[2].(map[string]interface{})["name"])

				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			case 3:
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(serviceAfterUpdate("my-svc-00045-jkl"))
			case 4:
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			}
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"GAMMA": "3",
			"ALPHA": "1",
			"BETA":  "2",
		})
		require.NoError(t, err)
	})

	t.Run("no_latest_created_revision", func(t *testing.T) {
		// After template PATCH succeeds, the GET returns no latestCreatedRevision.
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			switch callCount {
			case 1:
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
			case 2:
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			case 3:
				// GET returns service without latestCreatedRevision
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
			}
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no latestCreatedRevision")
	})

	t.Run("get_after_template_update_failure", func(t *testing.T) {
		// Template PATCH succeeds but the follow-up GET to discover the
		// new revision returns an error (e.g., persistent 500).
		// DoRequest retries 500 responses (up to 3 retries = 4 total
		// attempts per call), so the server must return 500 on all
		// retry attempts too.
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			switch {
			case callCount == 1:
				// GET service
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
			case callCount == 2:
				// PATCH template → done
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			default:
				// GET to discover revision → persistent 500 (includes DoRequest retries)
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintln(w, `{"error":{"message":"internal error"}}`)
			}
		}))
		defer srv.Close()

		rev, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 500 getting Cloud Run service after update")
		assert.Equal(t, "", rev, "revision should be empty when discovery GET fails")
		assert.Equal(t, 6, callCount, "should stop after failed discovery GET (includes DoRequest retries)")
	})

	t.Run("success_with_traffic_polling", func(t *testing.T) {
		// Traffic PATCH returns a pending LRO that must be polled.
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			switch callCount {
			case 1:
				// GET service
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
			case 2:
				// PATCH template → done immediately
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			case 3:
				// GET to discover new revision
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(serviceAfterUpdate("my-svc-00047-pqr"))
			case 4:
				// PATCH traffic → pending LRO
				assert.Equal(t, http.MethodPatch, r.Method)
				assert.Contains(t, r.URL.RawQuery, "updateMask=traffic")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"name": "projects/proj/locations/us-central1/operations/op-traffic-456",
					"done": false,
				})
			case 5:
				// Poll traffic LRO → done
				assert.Contains(t, r.URL.Path, "operations/op-traffic-456")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			}
		}))
		defer srv.Close()

		client := newTestClient(srv)
		client.pollDelay = immediateDelay
		rev, err := client.UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.NoError(t, err)
		assert.Equal(t, "my-svc-00047-pqr", rev)
		assert.Equal(t, 5, callCount, "should include traffic LRO poll")
	})

	t.Run("traffic_patch_failure_returns_revision", func(t *testing.T) {
		// If the traffic PATCH fails, the revision name is still returned.
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			switch callCount {
			case 1:
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
			case 2:
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			case 3:
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(serviceAfterUpdate("my-svc-00046-mno"))
			case 4:
				// Traffic PATCH fails
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
			}
		}))
		defer srv.Close()

		rev, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
		assert.Equal(t, "my-svc-00046-mno", rev, "revision should be returned even on traffic PATCH failure")
	})

	t.Run("traffic_lro_operation_error", func(t *testing.T) {
		// Traffic PATCH returns 200 with a pending LRO, but the LRO
		// completes with an error. The revision name should still be
		// returned since the template PATCH succeeded.
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			switch callCount {
			case 1:
				// GET service
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
			case 2:
				// PATCH template → done
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": true})
			case 3:
				// GET to discover revision
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(serviceAfterUpdate("my-svc-00048-stu"))
			case 4:
				// PATCH traffic → pending LRO
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"name": "projects/proj/locations/us-central1/operations/op-traffic-err",
					"done": false,
				})
			case 5:
				// Poll traffic LRO → done with error
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"done":  true,
					"error": map[string]interface{}{"message": "traffic routing quota exceeded"},
				})
			}
		}))
		defer srv.Close()

		rev, err := newTestClient(srv).UpdateServiceEnvVars(context.Background(), "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "traffic routing quota exceeded")
		assert.Equal(t, "my-svc-00048-stu", rev, "revision should be returned even when traffic LRO fails")
		assert.Equal(t, 5, callCount)
	})

	t.Run("context_canceled_before_request", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{})
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := newTestClient(srv).UpdateServiceEnvVars(ctx, "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})

	t.Run("context_canceled_during_polling", func(t *testing.T) {
		callCount := 0
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			switch callCount {
			case 1:
				// GET service
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{"image": "img", "env": []interface{}{}},
						},
					},
				})
			case 2:
				// PATCH template → pending LRO
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"name": "projects/proj/locations/us-central1/operations/op-789",
					"done": false,
				})
			default:
				// Poll — cancel the context so the next poll fails
				cancel()
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{"done": false})
			}
		}))
		defer srv.Close()

		_, err := newTestClient(srv).UpdateServiceEnvVars(ctx, "proj", "us-central1", "my-svc", map[string]string{
			"KEY": "val",
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.GreaterOrEqual(t, callCount, 3, "should reach polling before cancellation")
	})
}

// --- GetServiceTrafficEnvVars ---

func TestLiveGCFClient_GetServiceTrafficEnvVars(t *testing.T) {
	t.Run("reads_from_traffic_serving_revision", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount == 1 {
				// GET service — template differs from traffic revision.
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Contains(t, r.URL.Path, "/services/my-svc")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{
								"env": []interface{}{
									map[string]string{"name": "ALLOWED_ORGS", "value": ""},
								},
							},
						},
					},
					"trafficStatuses": []interface{}{
						map[string]interface{}{
							"type":     "TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION",
							"revision": "projects/proj/locations/us-central1/services/my-svc/revisions/my-svc-00001-abc",
							"percent":  100,
						},
					},
				})
				return
			}
			// GET revision — has the real env vars.
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Contains(t, r.URL.Path, "/revisions/my-svc-00001-abc")
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"containers": []interface{}{
					map[string]interface{}{
						"env": []interface{}{
							map[string]string{"name": "ALLOWED_ORGS", "value": "org-a,org-b"},
							map[string]string{"name": "ROLE_APP_IDS", "value": `{"org-a/coder":"1"}`},
						},
					},
				},
			})
		}))
		defer srv.Close()

		envVars, err := newTestClient(srv).GetServiceTrafficEnvVars(context.Background(), "proj", "us-central1", "my-svc")
		require.NoError(t, err)
		assert.Equal(t, "org-a,org-b", envVars["ALLOWED_ORGS"])
		assert.Equal(t, `{"org-a/coder":"1"}`, envVars["ROLE_APP_IDS"])
		assert.Equal(t, 2, callCount)
	})

	t.Run("falls_back_to_template_when_no_traffic_routing", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"template": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{
							"env": []interface{}{
								map[string]string{"name": "ALLOWED_ORGS", "value": "org-a"},
							},
						},
					},
				},
				"trafficStatuses": []interface{}{},
			})
		}))
		defer srv.Close()

		envVars, err := newTestClient(srv).GetServiceTrafficEnvVars(context.Background(), "proj", "us-central1", "my-svc")
		require.NoError(t, err)
		assert.Equal(t, "org-a", envVars["ALLOWED_ORGS"])
	})

	t.Run("service_not_found", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintln(w, `{"error":{"message":"not found"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).GetServiceTrafficEnvVars(context.Background(), "proj", "us-central1", "my-svc")
		require.ErrorIs(t, err, ErrCloudRunServiceNotFound)
	})

	t.Run("picks_highest_percent_revision_in_traffic_split", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{map[string]interface{}{}},
					},
					"trafficStatuses": []interface{}{
						map[string]interface{}{
							"type":     "TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION",
							"revision": "projects/proj/locations/us-central1/services/my-svc/revisions/canary-rev",
							"percent":  10,
						},
						map[string]interface{}{
							"type":     "TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION",
							"revision": "projects/proj/locations/us-central1/services/my-svc/revisions/stable-rev",
							"percent":  90,
						},
					},
				})
				return
			}
			// Should fetch the 90% revision, not the 10% canary.
			assert.Contains(t, r.URL.Path, "/revisions/stable-rev")
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"containers": []interface{}{
					map[string]interface{}{
						"env": []interface{}{
							map[string]string{"name": "ALLOWED_ORGS", "value": "org-a"},
						},
					},
				},
			})
		}))
		defer srv.Close()

		envVars, err := newTestClient(srv).GetServiceTrafficEnvVars(context.Background(), "proj", "us-central1", "my-svc")
		require.NoError(t, err)
		assert.Equal(t, "org-a", envVars["ALLOWED_ORGS"])
		assert.Equal(t, 2, callCount)
	})

	t.Run("falls_back_to_template_for_latest_type_with_no_revision", func(t *testing.T) {
		// TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST entries in trafficStatuses
		// should have resolved revision names. But if for some reason the
		// revision is empty (e.g., during reconciliation), fall back to template.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"template": map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{
							"env": []interface{}{
								map[string]string{"name": "ALLOWED_ORGS", "value": "template-org"},
							},
						},
					},
				},
				"trafficStatuses": []interface{}{
					map[string]interface{}{
						"type":     "TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST",
						"revision": "",
						"percent":  100,
					},
				},
			})
		}))
		defer srv.Close()

		envVars, err := newTestClient(srv).GetServiceTrafficEnvVars(context.Background(), "proj", "us-central1", "my-svc")
		require.NoError(t, err)
		assert.Equal(t, "template-org", envVars["ALLOWED_ORGS"])
	})

	t.Run("skips_zero_percent_traffic_entries", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{map[string]interface{}{}},
					},
					"trafficStatuses": []interface{}{
						map[string]interface{}{
							"revision": "projects/proj/locations/us-central1/services/my-svc/revisions/old-rev",
							"percent":  0,
						},
						map[string]interface{}{
							"revision": "projects/proj/locations/us-central1/services/my-svc/revisions/active-rev",
							"percent":  100,
						},
					},
				})
				return
			}
			assert.Contains(t, r.URL.Path, "/revisions/active-rev")
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"containers": []interface{}{
					map[string]interface{}{
						"env": []interface{}{
							map[string]string{"name": "ALLOWED_ORGS", "value": "active-org"},
						},
					},
				},
			})
		}))
		defer srv.Close()

		envVars, err := newTestClient(srv).GetServiceTrafficEnvVars(context.Background(), "proj", "us-central1", "my-svc")
		require.NoError(t, err)
		assert.Equal(t, "active-org", envVars["ALLOWED_ORGS"])
	})

	t.Run("errors_on_empty_containers_in_revision", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{map[string]interface{}{}},
					},
					"trafficStatuses": []interface{}{
						map[string]interface{}{
							"revision": "projects/proj/locations/us-central1/services/my-svc/revisions/empty-rev",
							"percent":  100,
						},
					},
				})
				return
			}
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"containers": []interface{}{},
			})
		}))
		defer srv.Close()

		_, err := newTestClient(srv).GetServiceTrafficEnvVars(context.Background(), "proj", "us-central1", "my-svc")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has no containers")
	})

	t.Run("errors_on_invalid_revision_name_format", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"template": map[string]interface{}{
					"containers": []interface{}{map[string]interface{}{}},
				},
				"trafficStatuses": []interface{}{
					map[string]interface{}{
						"revision": "../../../evil-path",
						"percent":  100,
					},
				},
			})
		}))
		defer srv.Close()

		_, err := newTestClient(srv).GetServiceTrafficEnvVars(context.Background(), "proj", "us-central1", "my-svc")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected traffic revision name format")
	})

	t.Run("revision_fetch_error", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{map[string]interface{}{}},
					},
					"trafficStatuses": []interface{}{
						map[string]interface{}{
							"revision": "projects/proj/locations/us-central1/services/my-svc/revisions/rev-1",
							"percent":  100,
						},
					},
				})
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintln(w, `{"error":{"message":"internal error"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).GetServiceTrafficEnvVars(context.Background(), "proj", "us-central1", "my-svc")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 500")
	})

	t.Run("reads_from_short_revision_name_in_traffic", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount == 1 {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Contains(t, r.URL.Path, "/services/my-svc")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"containers": []interface{}{
							map[string]interface{}{
								"env": []interface{}{
									map[string]string{"name": "ALLOWED_ORGS", "value": ""},
								},
							},
						},
					},
					"trafficStatuses": []interface{}{
						map[string]interface{}{
							"type":     "TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION",
							"revision": "my-svc-00114-fm9",
							"percent":  100,
						},
					},
				})
				return
			}
			// Verify the revision URL is properly constructed from the short name.
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Contains(t, r.URL.Path, "/projects/proj/locations/us-central1/services/my-svc/revisions/my-svc-00114-fm9")
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"containers": []interface{}{
					map[string]interface{}{
						"env": []interface{}{
							map[string]string{"name": "ALLOWED_ORGS", "value": "org-short"},
						},
					},
				},
			})
		}))
		defer srv.Close()

		envVars, err := newTestClient(srv).GetServiceTrafficEnvVars(context.Background(), "proj", "us-central1", "my-svc")
		require.NoError(t, err)
		assert.Equal(t, "org-short", envVars["ALLOWED_ORGS"])
		assert.Equal(t, 2, callCount)
	})
}

// --- GetServiceRevisionInfo (short revision names) ---

func TestLiveGCFClient_GetServiceRevisionInfo_ShortRevisionName(t *testing.T) {
	t.Run("constructs_revision_url_from_short_name", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			switch callCount {
			case 1:
				// GET service
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Contains(t, r.URL.Path, "/services/my-svc")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"template": map[string]interface{}{
						"revision": "my-svc-00042-abc",
						"containers": []interface{}{map[string]interface{}{
							"image": "image-a",
						}},
					},
					"trafficStatuses": []interface{}{
						map[string]interface{}{
							"type":     "TRAFFIC_TARGET_ALLOCATION_TYPE_REVISION",
							"revision": "my-svc-00042-abc",
							"percent":  100,
						},
					},
					"latestReadyRevision": "my-svc-00042-abc",
				})
			case 2:
				// GET revisions list
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Contains(t, r.URL.Path, "/revisions")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"revisions": []interface{}{},
				})
			case 3:
				// GET revision by short-name-constructed URL
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Contains(t, r.URL.Path, "/projects/proj/locations/us-central1/services/my-svc/revisions/my-svc-00042-abc")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"containers": []interface{}{
						map[string]interface{}{
							"image": "image-a",
							"env": []interface{}{
								map[string]string{"name": "ALLOWED_ORGS", "value": "org-x"},
							},
						},
					},
				})
			}
		}))
		defer srv.Close()

		info, err := newTestClient(srv).GetServiceRevisionInfo(context.Background(), "proj", "us-central1", "my-svc")
		require.NoError(t, err)
		require.NotNil(t, info)
		assert.Equal(t, "my-svc-00042-abc", info.TrafficRevisionShort)
		assert.Equal(t, "image-a", info.TemplateImage)
		assert.Equal(t, "image-a", info.TrafficImage)
		assert.Equal(t, "org-x", info.TrafficEnvVars["ALLOWED_ORGS"])
		assert.Equal(t, 3, callCount)
	})
}

// --- waitForIAMOperation ---

func TestLiveGCFClient_waitForIAMOperation(t *testing.T) {
	t.Run("done immediately", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Fatal("should not reach server when operation is already done")
		}))
		defer srv.Close()

		body := strings.NewReader(`{"name":"operations/op-1","done":true}`)
		err := newTestClient(srv).waitForIAMOperation(context.Background(), body)
		require.NoError(t, err)
	})

	t.Run("done with error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Fatal("should not reach server when operation is already done")
		}))
		defer srv.Close()

		body := strings.NewReader(`{"name":"operations/op-1","done":true,"error":{"message":"quota exceeded"}}`)
		err := newTestClient(srv).waitForIAMOperation(context.Background(), body)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota exceeded")
	})

	t.Run("not done with empty name returns error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Fatal("should not reach server when operation has no name")
		}))
		defer srv.Close()

		body := strings.NewReader(`{"done":false}`)
		err := newTestClient(srv).waitForIAMOperation(context.Background(), body)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "IAM operation returned no name and is not done")
	})

	t.Run("not done with name polls until done", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			w.WriteHeader(http.StatusOK)
			if callCount == 1 {
				fmt.Fprintln(w, `{"done":false}`)
			} else {
				fmt.Fprintln(w, `{"done":true}`)
			}
		}))
		defer srv.Close()

		body := strings.NewReader(`{"name":"operations/iam-poll-op","done":false}`)
		err := newTestClient(srv).waitForIAMOperation(context.Background(), body)
		require.NoError(t, err)
		assert.Equal(t, 2, callCount)
	})
}

// --- WaitForOperation ---

func TestLiveGCFClient_WaitForOperation(t *testing.T) {
	t.Run("completes on second poll", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			w.WriteHeader(http.StatusOK)
			if callCount == 1 {
				fmt.Fprintln(w, `{"done":false}`)
			} else {
				fmt.Fprintln(w, `{"done":true}`)
			}
		}))
		defer srv.Close()

		client := newTestClient(srv)
		client.pollDelay = immediateDelay
		err := client.WaitForOperation(context.Background(), "operations/op-1")
		require.NoError(t, err)
		assert.Equal(t, 2, callCount)
	})

	t.Run("operation error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"done":true,"error":{"message":"deploy failed"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).WaitForOperation(context.Background(), "operations/op-2")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "deploy failed")
	})

	t.Run("context canceled", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"done":false}`)
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := newTestClient(srv).WaitForOperation(ctx, "operations/op-3")
		require.Error(t, err)
	})
}

// --- GetProjectNumber ---

func TestLiveGCFClient_GetProjectNumber(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]string{"projectNumber": "123456789"})
		}))
		defer srv.Close()

		num, err := newTestClient(srv).GetProjectNumber(context.Background(), "my-project")
		require.NoError(t, err)
		assert.Equal(t, "123456789", num)
	})

	t.Run("empty project number", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]string{"projectNumber": ""})
		}))
		defer srv.Close()

		_, err := newTestClient(srv).GetProjectNumber(context.Background(), "proj")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty project number")
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"denied"}}`)
		}))
		defer srv.Close()

		_, err := newTestClient(srv).GetProjectNumber(context.Background(), "proj")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})
}

// --- DisableSecretVersion ---

func TestLiveGCFClient_DisableSecretVersion(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount == 1 {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Contains(t, r.URL.Path, "secrets/my-secret/versions/latest")
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]string{
					"name": "projects/123/secrets/my-secret/versions/5",
				})
				return
			}
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Contains(t, r.URL.Path, "projects/123/secrets/my-secret/versions/5:disable")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).DisableSecretVersion(context.Background(), "proj", "my-secret")
		require.NoError(t, err)
		assert.Equal(t, 2, callCount)
	})

	t.Run("not found is idempotent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		err := newTestClient(srv).DisableSecretVersion(context.Background(), "proj", "missing")
		require.NoError(t, err)
	})

	t.Run("resolve_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DisableSecretVersion(context.Background(), "proj", "secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403 resolving latest")
	})

	t.Run("disable_error", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]string{
					"name": "projects/123/secrets/s/versions/2",
				})
				return
			}
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DisableSecretVersion(context.Background(), "proj", "secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403 disabling")
	})

	t.Run("empty_version_name", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]string{"name": ""})
		}))
		defer srv.Close()

		err := newTestClient(srv).DisableSecretVersion(context.Background(), "proj", "secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not match expected pattern")
	})

	t.Run("malformed_version_name", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]string{"name": "../../evil/path"})
		}))
		defer srv.Close()

		err := newTestClient(srv).DisableSecretVersion(context.Background(), "proj", "secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not match expected pattern")
	})

	t.Run("decode_failure", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, "not json")
		}))
		defer srv.Close()

		err := newTestClient(srv).DisableSecretVersion(context.Background(), "proj", "secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "decoding secret version metadata")
	})

	t.Run("post_404_idempotent", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]string{
					"name": "projects/123/secrets/s/versions/2",
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		err := newTestClient(srv).DisableSecretVersion(context.Background(), "proj", "secret")
		require.NoError(t, err)
	})
}

// --- DeleteSecret ---

func TestLiveGCFClient_DeleteSecret(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodDelete, r.Method)
			assert.Contains(t, r.URL.Path, "secrets/my-secret")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteSecret(context.Background(), "proj", "my-secret")
		require.NoError(t, err)
	})

	t.Run("not found is idempotent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteSecret(context.Background(), "proj", "missing")
		require.NoError(t, err)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteSecret(context.Background(), "proj", "secret")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})
}

// --- DisableWIFProvider ---

func TestLiveGCFClient_DisableWIFProvider(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPatch, r.Method)
			assert.Contains(t, r.URL.RawQuery, "updateMask=disabled")
			var body map[string]interface{}
			json.NewDecoder(r.Body).Decode(&body)
			assert.Equal(t, true, body["disabled"])
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/disable-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DisableWIFProvider(context.Background(), "123", "pool", "prov")
		require.NoError(t, err)
	})

	t.Run("not found is idempotent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		err := newTestClient(srv).DisableWIFProvider(context.Background(), "123", "pool", "missing")
		require.NoError(t, err)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DisableWIFProvider(context.Background(), "123", "pool", "prov")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})
}

// --- DeleteWIFProvider ---

func TestLiveGCFClient_DeleteWIFProvider(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodDelete, r.Method)
			assert.Contains(t, r.URL.Path, "providers/prov")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/delete-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteWIFProvider(context.Background(), "123", "pool", "prov")
		require.NoError(t, err)
	})

	t.Run("not found is idempotent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteWIFProvider(context.Background(), "123", "pool", "missing")
		require.NoError(t, err)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteWIFProvider(context.Background(), "123", "pool", "prov")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})
}

// --- iamAudience ---

func TestIAMAudience(t *testing.T) {
	got := iamAudience("123456789", "fullsend-pool", "github-oidc")
	assert.Equal(t, "https://iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/fullsend-pool/providers/github-oidc", got)
}

// --- DeleteFunction ---

func TestLiveGCFClient_DeleteFunction(t *testing.T) {
	t.Run("success with operation", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callCount++
			if callCount == 1 {
				assert.Equal(t, http.MethodDelete, r.Method)
				assert.Contains(t, r.URL.Path, "functions/fullsend-mint")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"name":"operations/delete-fn-op","done":true}`)
			} else {
				// WaitForOperation poll
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, `{"name":"operations/delete-fn-op","done":true}`)
			}
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteFunction(context.Background(), "proj", "us-central1", "fullsend-mint")
		require.NoError(t, err)
	})

	t.Run("success without operation name", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodDelete, r.Method)
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteFunction(context.Background(), "proj", "us-central1", "fullsend-mint")
		require.NoError(t, err)
	})

	t.Run("not found is idempotent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteFunction(context.Background(), "proj", "us-central1", "missing")
		require.NoError(t, err)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteFunction(context.Background(), "proj", "us-central1", "fn")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})
}

// --- DeleteServiceAccount ---

func TestLiveGCFClient_DeleteServiceAccount(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodDelete, r.Method)
			assert.Contains(t, r.URL.Path, "serviceAccounts/")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteServiceAccount(context.Background(), "proj", "sa@proj.iam.gserviceaccount.com")
		require.NoError(t, err)
	})

	t.Run("not found is idempotent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteServiceAccount(context.Background(), "proj", "missing@proj.iam.gserviceaccount.com")
		require.NoError(t, err)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteServiceAccount(context.Background(), "proj", "sa@proj.iam.gserviceaccount.com")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})
}

// --- DeleteWIFPool ---

func TestLiveGCFClient_DeleteWIFPool(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodDelete, r.Method)
			assert.Contains(t, r.URL.Path, "workloadIdentityPools/fullsend-pool")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/delete-pool-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteWIFPool(context.Background(), "123456789", "fullsend-pool")
		require.NoError(t, err)
	})

	t.Run("not found is idempotent", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteWIFPool(context.Background(), "123456789", "missing-pool")
		require.NoError(t, err)
	})

	t.Run("error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintln(w, `{"error":{"message":"permission denied"}}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).DeleteWIFPool(context.Background(), "123456789", "pool")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected status 403")
	})
}

// --- IAM quota retry (429) for CreateWIFPool and CreateServiceAccount ---

func TestLiveGCFClient_CreateWIFPool_RetriesOn429(t *testing.T) {
	origDelay := iamRetryDelay
	iamRetryDelay = func(_ int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { iamRetryDelay = origDelay })

	t.Run("succeeds after transient 429", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"name":"operations/pool-op","done":true}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateWIFPool(context.Background(), "123", "pool", "Pool")
		require.NoError(t, err)
		assert.Equal(t, 2, callCount)
	})
}

func TestLiveGCFClient_CreateServiceAccount_RetriesOn429(t *testing.T) {
	origDelay := iamRetryDelay
	iamRetryDelay = func(_ int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { iamRetryDelay = origDelay })

	t.Run("succeeds after transient 429", func(t *testing.T) {
		callCount := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			callCount++
			if callCount == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, `{"email":"sa@proj.iam.gserviceaccount.com"}`)
		}))
		defer srv.Close()

		err := newTestClient(srv).CreateServiceAccount(context.Background(), "proj", "sa", "SA")
		require.NoError(t, err)
		assert.Equal(t, 2, callCount)
	})
}

// --- encodeBase64 ---

func TestEncodeBase64(t *testing.T) {
	result := encodeBase64([]byte("hello"))
	assert.Equal(t, "aGVsbG8=", result)
}

func TestNewLiveGCFClient_SetsQuotaProject(t *testing.T) {
	c := NewLiveGCFClient("target-project")
	assert.Equal(t, "target-project", c.Client.QuotaProject)
}

func TestNewLiveGCFClient_EmptyQuotaProject(t *testing.T) {
	c := NewLiveGCFClient("")
	assert.Empty(t, c.Client.QuotaProject)
}
