package cf

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testMintHost = "mint.example.com"

// unrelatedRule is a zone rule the mint does not own.
var unrelatedRule = RulesetRule{
	ID:          "other-1",
	Action:      "managed_challenge",
	Expression:  `ip.src.country eq "XX"`,
	Description: "operator rule",
	Enabled:     true,
}

// --- MintWAFRules ---

func TestMintWAFRules_ScopedToHostname(t *testing.T) {
	rules := MintWAFRules("Mint.Example.COM")
	require.Len(t, rules, 2)
	for _, r := range rules {
		assert.Equal(t, "block", r.Action)
		assert.True(t, r.Enabled)
		assert.True(t, strings.HasPrefix(r.Expression, `(lower(http.host) eq "mint.example.com") and `),
			"rule must be scoped to the lowercased hostname: %s", r.Expression)
		key, owned := wafOwnedRuleKey(r, testMintHost)
		assert.True(t, owned, "rule must carry the ownership marker: %s", r.Description)
		assert.NotEmpty(t, key)
	}
	assert.Equal(t, "fullsend-mint-waf:mint.example.com:method-path"+wafRuleDescriptionSuffix, rules[0].Description)
	assert.Equal(t, "fullsend-mint-waf:mint.example.com:content-type"+wafRuleDescriptionSuffix, rules[1].Description)
}

func TestMintWAFRules_CoverMintRoutes(t *testing.T) {
	rules := MintWAFRules(testMintHost)
	methodPath := rules[0].Expression
	for _, want := range []string{
		`http.request.method eq "GET" and http.request.uri.path in {"/health" "/v1/status"}`,
		`http.request.method eq "POST" and http.request.uri.path in {"/" "/v1/token" "/v1/bot-role"}`,
	} {
		assert.Contains(t, methodPath, want)
	}
	contentType := rules[1].Expression
	assert.Contains(t, contentType, `http.request.method eq "POST"`)
	assert.Contains(t, contentType, `not any(lower(http.request.headers["content-type"][*])[*] contains "application/json")`)
}

func TestMintWAFRules_FreePlanFeaturesOnly(t *testing.T) {
	// The Free plan has no regex operator and no request body fields
	// (http.request.body.size is Enterprise only). Fail if a rule
	// starts relying on them.
	for _, r := range MintWAFRules(testMintHost) {
		for _, forbidden := range []string{" matches ", " ~ ", "http.request.body", "cf.bot_management", "cf.waf.score"} {
			assert.NotContains(t, r.Expression, forbidden)
		}
		assert.Equal(t, "block", r.Action, "only Free-plan actions are used")
	}
}

func TestWAFOwnedRuleKey(t *testing.T) {
	cases := []struct {
		desc    string
		wantKey wafRuleKey
		owned   bool
	}{
		{"fullsend-mint-waf:mint.example.com:method-path (managed)", wafRuleMethodPath, true},
		{"fullsend-mint-waf:mint.example.com:content-type", wafRuleContentType, true},
		{"fullsend-mint-waf:mint.example.com.evil:method-path", "", false},
		{"fullsend-mint-waf:other.example.com:method-path", "", false},
		{"operator rule", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		key, owned := wafOwnedRuleKey(RulesetRule{Description: tc.desc}, testMintHost)
		assert.Equal(t, tc.owned, owned, tc.desc)
		assert.Equal(t, tc.wantKey, key, tc.desc)
	}
}

func TestIsWorkersDevHostname(t *testing.T) {
	assert.True(t, IsWorkersDevHostname("fullsend-mint.acme.workers.dev"))
	assert.True(t, IsWorkersDevHostname("Mint.Acme.Workers.Dev."))
	assert.True(t, IsWorkersDevHostname("workers.dev"))
	assert.False(t, IsWorkersDevHostname("mint.fullsend.sh"))
	assert.False(t, IsWorkersDevHostname("notworkers.dev"))
}

// --- test helpers ---

// rawOf encodes a rule as the raw JSON the API would return.
func rawOf(t *testing.T, r RulesetRule) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(r)
	require.NoError(t, err)
	return b
}

func rawsOf(t *testing.T, rules ...RulesetRule) []json.RawMessage {
	t.Helper()
	out := make([]json.RawMessage, 0, len(rules))
	for _, r := range rules {
		out = append(out, rawOf(t, r))
	}
	return out
}

// rulesOf decodes raw rules into the fields the mint manages.
func rulesOf(t *testing.T, raws []json.RawMessage) []RulesetRule {
	t.Helper()
	out := make([]RulesetRule, 0, len(raws))
	for _, raw := range raws {
		var r RulesetRule
		require.NoError(t, json.Unmarshal(raw, &r))
		out = append(out, r)
	}
	return out
}

// ownRules returns the mint's desired rules for testMintHost with IDs
// own-1, own-2.
func ownRules() []RulesetRule {
	own := MintWAFRules(testMintHost)
	own[0].ID, own[1].ID = "own-1", "own-2"
	return own
}

// --- reconcileMintWAF ---

func TestReconcileMintWAF_UnchangedMakesNoCalls(t *testing.T) {
	fake := &fakeCloudflareAPIClient{}
	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFUnchanged)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{}, res)
	assert.Empty(t, fake.rulesetCalls)
}

func TestReconcileMintWAF_EnableOnEmptyZoneThenRepeatIsNoop(t *testing.T) {
	// Given a zone with no custom rules entry point
	fake := &fakeCloudflareAPIClient{}

	// When --waf runs, the entry point is created with only the mint rules
	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Created: 2}, res)
	assert.Equal(t, []string{"get zone-1", "create zone-1"}, fake.rulesetCalls)
	require.NotNil(t, fake.ruleset)
	require.Len(t, fake.ruleset.Rules, 2)
	desired := MintWAFRules(testMintHost)
	for i, r := range rulesOf(t, fake.ruleset.Rules) {
		assert.True(t, sameWAFRule(r, desired[i]))
	}

	// When --waf runs again, nothing changes and nothing is written
	fake.rulesetCalls = nil
	res, err = reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Unchanged: 2}, res)
	assert.Equal(t, []string{"get zone-1"}, fake.rulesetCalls)
	assert.Len(t, fake.ruleset.Rules, 2)
}

// An existing entry point is updated with exactly one write that holds
// every existing rule plus the mint's rules, however many rules change.
func TestReconcileMintWAF_EnablePreservesUnrelatedAndOtherHostRulesInOneWrite(t *testing.T) {
	otherHost := MintWAFRules("mint-stage.example.com")
	otherHost[0].ID, otherHost[1].ID = "stage-1", "stage-2"
	existing := rawsOf(t, unrelatedRule, otherHost[0], otherHost[1])
	fake := &fakeCloudflareAPIClient{ruleset: &Ruleset{ID: "rs-9", Rules: existing}}

	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Created: 2}, res)
	assert.Equal(t, []string{"get zone-1", "replace zone-1"}, fake.rulesetCalls)
	require.Len(t, fake.written, 5)
	for i, raw := range existing {
		assert.Equal(t, string(raw), string(fake.written[i]), "unowned rule %d must be written back unchanged", i)
	}
	desired := MintWAFRules(testMintHost)
	for i, r := range rulesOf(t, fake.written[3:]) {
		assert.True(t, sameWAFRule(r, desired[i]))
	}
}

// Fields the mint does not model must survive the read-merge-write cycle,
// both on rules it does not own and on its own rules when it updates them.
func TestReconcileMintWAF_PreservesUnknownFields(t *testing.T) {
	const (
		unownedRaw = `{"id":"u-1","action":"skip","expression":"true","description":"operator","enabled":true,` +
			`"ref":"abc123","version":"7","last_updated":"2026-01-02T03:04:05Z",` +
			`"action_parameters":{"ruleset":"current","phases":["http_ratelimit"],"big":12345678901234567890},` +
			`"logging":{"enabled":true},"future_field":{"nested":[1,2,{"x":null}]}}`
		// A rule this package cannot decode into its model (non-string
		// description) is not provably owned, so it is kept as is.
		odd = `{"id":"u-2","description":5,"mystery":"yes"}`
	)
	drifted := MintWAFRules(testMintHost)[0]
	drifted.Enabled = false
	driftedRaw := fmt.Sprintf(`{"id":"own-1","ref":"keep-me","action":%q,"expression":%q,"description":%q,"enabled":false,"logging":{"enabled":true}}`,
		drifted.Action, drifted.Expression, drifted.Description)

	fake := &fakeCloudflareAPIClient{ruleset: &Ruleset{ID: "rs-9", Name: "default", Description: "zone rules", Rules: []json.RawMessage{
		json.RawMessage(unownedRaw), json.RawMessage(driftedRaw), json.RawMessage(odd),
	}}}

	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Created: 1, Updated: 1}, res)
	assert.Equal(t, []string{"get zone-1", "replace zone-1"}, fake.rulesetCalls)
	require.Len(t, fake.written, 4)
	assert.Equal(t, unownedRaw, string(fake.written[0]), "unowned rule is written back byte for byte")
	assert.Equal(t, odd, string(fake.written[2]))

	var updated map[string]any
	require.NoError(t, json.Unmarshal(fake.written[1], &updated))
	assert.Equal(t, "own-1", updated["id"])
	assert.Equal(t, "keep-me", updated["ref"], "unknown fields of an updated owned rule are kept")
	assert.Equal(t, map[string]any{"enabled": true}, updated["logging"])
	assert.Equal(t, true, updated["enabled"], "the managed fields are repaired")
	assert.Equal(t, MintWAFRules(testMintHost)[0].Expression, updated["expression"])

	assert.Equal(t, "default", fake.writtenRuleset.Name, "the ruleset's name is sent back")
	assert.Equal(t, "zone rules", fake.writtenRuleset.Description)
}

// An operator who changes a mint-owned rule to Skip leaves Skip-only
// action_parameters and logging on it. Repairing the action back to block
// must drop them, or Cloudflare would reject the whole replacement.
func TestReconcileMintWAF_SkipToBlockDropsActionDependentFields(t *testing.T) {
	desired := MintWAFRules(testMintHost)
	skipRaw := fmt.Sprintf(`{"id":"own-1","ref":"keep-me","action":"skip","expression":%q,"description":%q,"enabled":true,`+
		`"action_parameters":{"ruleset":"current"},"logging":{"enabled":true}}`,
		desired[0].Expression, desired[0].Description)
	sameActionRaw := fmt.Sprintf(`{"id":"own-2","action":"block","expression":%q,"description":%q,"enabled":false,`+
		`"action_parameters":{"response":{"status_code":403,"content":"no","content_type":"text/plain"}}}`,
		desired[1].Expression, desired[1].Description)
	fake := &fakeCloudflareAPIClient{ruleset: &Ruleset{ID: "rs-9", Rules: []json.RawMessage{
		json.RawMessage(skipRaw), json.RawMessage(sameActionRaw),
	}}}

	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Updated: 2}, res)
	require.Len(t, fake.written, 2)

	var repaired map[string]any
	require.NoError(t, json.Unmarshal(fake.written[0], &repaired))
	assert.Equal(t, "block", repaired["action"])
	assert.NotContains(t, repaired, "action_parameters", "Skip parameters are invalid for block")
	assert.NotContains(t, repaired, "logging")
	assert.Equal(t, "own-1", repaired["id"])
	assert.Equal(t, "keep-me", repaired["ref"], "unrelated fields are still kept")

	var sameAction map[string]any
	require.NoError(t, json.Unmarshal(fake.written[1], &sameAction))
	assert.Contains(t, sameAction, "action_parameters", "an unchanged action keeps its parameters")
}

func TestReconcileMintWAF_EnableRepairsDriftDuplicatesAndStaleKeysInOneWrite(t *testing.T) {
	desired := MintWAFRules(testMintHost)
	drifted := desired[0]
	drifted.ID = "own-1"
	drifted.Expression = `http.host eq "mint.example.com"`
	drifted.Enabled = false
	current := desired[1]
	current.ID = "own-2"
	duplicate := desired[1]
	duplicate.ID = "own-3"
	stale := RulesetRule{
		ID:          "own-4",
		Action:      "block",
		Expression:  "true",
		Description: wafRuleMarker(testMintHost, "body-size"),
		Enabled:     true,
	}
	fake := &fakeCloudflareAPIClient{ruleset: &Ruleset{
		ID:    "rs-9",
		Rules: rawsOf(t, unrelatedRule, drifted, current, duplicate, stale),
	}}

	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Updated: 1, Unchanged: 1, Deleted: 2}, res)
	assert.Equal(t, []string{"get zone-1", "replace zone-1"}, fake.rulesetCalls)
	require.Len(t, fake.ruleset.Rules, 3)
	got := rulesOf(t, fake.ruleset.Rules)
	assert.Equal(t, unrelatedRule, got[0])
	assert.Equal(t, "own-1", got[1].ID, "an updated rule keeps its position and ID")
	assert.True(t, sameWAFRule(got[1], desired[0]))
	assert.Equal(t, "own-2", got[2].ID)

	// A repeat converges: no further write.
	fake.rulesetCalls = nil
	res, err = reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Unchanged: 2}, res)
	assert.Equal(t, []string{"get zone-1"}, fake.rulesetCalls)
}

// The whole result is one write, so the Free plan's custom rule quota is
// checked against the final rules list: a zone at quota that drops a
// duplicate and adds a rule converges in one request.
func TestReconcileMintWAF_EnableAtQuotaConvergesInOneWrite(t *testing.T) {
	// Given a zone at the five-rule quota: three unrelated rules, the
	// method-path rule and a duplicate of it, with content-type missing
	desired := MintWAFRules(testMintHost)
	unrelated := make([]RulesetRule, 3)
	for i := range unrelated {
		unrelated[i] = unrelatedRule
		unrelated[i].ID = fmt.Sprintf("other-%d", i+1)
	}
	methodPath := desired[0]
	methodPath.ID = "own-1"
	duplicate := desired[0]
	duplicate.ID = "own-2"
	fake := &fakeCloudflareAPIClient{
		maxRules: 5,
		ruleset: &Ruleset{
			ID:    "rs-9",
			Rules: rawsOf(t, append(unrelated, methodPath, duplicate)...),
		},
	}

	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Created: 1, Unchanged: 1, Deleted: 1}, res)
	assert.Equal(t, []string{"get zone-1", "replace zone-1"}, fake.rulesetCalls)
	require.Len(t, fake.ruleset.Rules, 5)
	got := rulesOf(t, fake.ruleset.Rules)
	assert.Equal(t, "own-1", got[3].ID)
	assert.True(t, sameWAFRule(got[4], desired[1]))
}

func TestReconcileMintWAF_DisableRemovesOnlyOwnedRulesInOneWrite(t *testing.T) {
	own := ownRules()
	otherHost := MintWAFRules("mint-stage.example.com")
	otherHost[0].ID, otherHost[1].ID = "stage-1", "stage-2"
	fake := &fakeCloudflareAPIClient{ruleset: &Ruleset{
		ID:    "rs-9",
		Rules: rawsOf(t, own[0], unrelatedRule, otherHost[0], own[1], otherHost[1]),
	}}

	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFDisable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Deleted: 2}, res)
	assert.Equal(t, []string{"get zone-1", "replace zone-1"}, fake.rulesetCalls)
	assert.Equal(t, []RulesetRule{unrelatedRule, otherHost[0], otherHost[1]}, rulesOf(t, fake.ruleset.Rules))

	// A repeat --no-waf is a no-op.
	fake.rulesetCalls = nil
	res, err = reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFDisable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{}, res)
	assert.Equal(t, []string{"get zone-1"}, fake.rulesetCalls)
}

// Removing the last rule must send an empty list, not null: a PUT with
// no rules array would be rejected or ignored.
func TestReconcileMintWAF_DisableLastRulesSendsEmptyList(t *testing.T) {
	fake := &fakeCloudflareAPIClient{ruleset: &Ruleset{ID: "rs-9", Rules: rawsOf(t, ownRules()...)}}
	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFDisable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Deleted: 2}, res)
	require.NotNil(t, fake.written)
	assert.Empty(t, fake.written)
}

func TestReconcileMintWAF_DisableWithoutEntrypointIsNoop(t *testing.T) {
	fake := &fakeCloudflareAPIClient{}
	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFDisable)
	require.NoError(t, err)
	assert.Equal(t, WAFResult{}, res)
	assert.Equal(t, []string{"get zone-1"}, fake.rulesetCalls)
	assert.Nil(t, fake.ruleset, "--no-waf must not create an entry point")
}

func TestReconcileMintWAF_ForbiddenNamesPermission(t *testing.T) {
	forbidden := &APIError{StatusCode: http.StatusForbidden, Body: `{"errors":[{"code":10000}]}`}
	cases := map[string]*fakeCloudflareAPIClient{
		"get":     {getRulesetErr: forbidden},
		"create":  {createRuleErr: forbidden},
		"replace": {ruleset: &Ruleset{ID: "rs-9"}, replaceRuleErr: forbidden},
	}
	for name, fake := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "Zone > Zone WAF > Edit")
			var apiErr *APIError
			assert.ErrorAs(t, err, &apiErr)
		})
	}
}

// A write Cloudflare rejected with an HTTP 4xx response changes nothing:
// the one write is all or nothing, the result counts no changes and no
// retry or second write is attempted.
func TestReconcileMintWAF_RejectedWriteChangesNothing(t *testing.T) {
	own := ownRules()
	drifted := own[0]
	drifted.Enabled = false
	existing := rawsOf(t, unrelatedRule, drifted)
	fake := &fakeCloudflareAPIClient{
		ruleset:        &Ruleset{ID: "rs-9", Rules: existing},
		replaceRuleErr: &APIError{StatusCode: http.StatusBadRequest, Body: "bad rule"},
	}
	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "Zone WAF", "non-403 errors carry no permission hint")
	assert.NotContains(t, err.Error(), "outcome is unknown")
	assert.Equal(t, WAFResult{}, res)
	assert.Equal(t, 1, fake.rulesetWrites())
	assert.Equal(t, existing, fake.ruleset.Rules)
}

// A failure that is not a confirmed rejection does not prove the write
// failed. The result keeps the planned counts and is flagged
// indeterminate, so the caller cannot report them as zero changes.
func TestReconcileMintWAF_UnconfirmedWriteFailureIsIndeterminate(t *testing.T) {
	own := ownRules()
	drifted := own[0]
	drifted.Enabled = false
	existing := rawsOf(t, unrelatedRule, drifted)
	for name, writeErr := range map[string]error{
		"subprocess": fmt.Errorf("cf CLI command failed: signal: killed"),
		"5xx":        &APIError{StatusCode: http.StatusBadGateway},
		"timeout":    &APIError{StatusCode: http.StatusRequestTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeCloudflareAPIClient{ruleset: &Ruleset{ID: "rs-9", Rules: existing}}
			api := &commitThenFailWAFAPI{fakeCloudflareAPIClient: fake, err: writeErr}

			res, err := reconcileMintWAF(context.Background(), api, "zone-1", testMintHost, WAFEnable)
			require.ErrorIs(t, err, writeErr)
			assert.Contains(t, err.Error(), "outcome is unknown")
			assert.Equal(t, WAFResult{Created: 1, Updated: 1, Indeterminate: true}, res)
			assert.NotEqual(t, existing, fake.ruleset.Rules, "the write was committed despite the error")
		})
	}
}

// The same holds when the zone has no entry point and the create fails
// after committing.
func TestReconcileMintWAF_UnconfirmedCreateFailureIsIndeterminate(t *testing.T) {
	fake := &fakeCloudflareAPIClient{}
	api := &commitThenFailWAFAPI{fakeCloudflareAPIClient: fake, err: fmt.Errorf("cf CLI command failed: signal: killed")}

	res, err := reconcileMintWAF(context.Background(), api, "zone-1", testMintHost, WAFEnable)
	require.Error(t, err)
	assert.Equal(t, WAFResult{Created: 2, Indeterminate: true}, res)
	require.NotNil(t, fake.ruleset)
	assert.Len(t, fake.ruleset.Rules, 2)
}

// commitThenFailWAFAPI commits each write and then returns err, as a
// lost response or a cancelled cf subprocess does after Cloudflare has
// accepted the request.
type commitThenFailWAFAPI struct {
	*fakeCloudflareAPIClient
	err error
}

func (c *commitThenFailWAFAPI) ReplaceCustomRulesEntrypoint(ctx context.Context, zoneID string, rs *Ruleset, rules []json.RawMessage) error {
	if err := c.fakeCloudflareAPIClient.ReplaceCustomRulesEntrypoint(ctx, zoneID, rs, rules); err != nil {
		return err
	}
	return c.err
}

func (c *commitThenFailWAFAPI) CreateCustomRulesEntrypoint(ctx context.Context, zoneID string, rules []json.RawMessage) error {
	if err := c.fakeCloudflareAPIClient.CreateCustomRulesEntrypoint(ctx, zoneID, rules); err != nil {
		return err
	}
	return c.err
}

// Exceeding the plan's rule quota fails the whole write and leaves the
// ruleset as it was; no partial set of mint rules is applied. The fake
// returns a plain error, which the reconcile cannot tell from an
// unconfirmed failure, so the result is indeterminate.
func TestReconcileMintWAF_QuotaFailureIsAtomic(t *testing.T) {
	unrelated := make([]RulesetRule, 5)
	for i := range unrelated {
		unrelated[i] = unrelatedRule
		unrelated[i].ID = fmt.Sprintf("other-%d", i+1)
	}
	existing := rawsOf(t, unrelated...)
	fake := &fakeCloudflareAPIClient{maxRules: 5, ruleset: &Ruleset{ID: "rs-9", Rules: existing}}

	res, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "quota")
	assert.Equal(t, WAFResult{Created: 2, Indeterminate: true}, res)
	assert.Equal(t, 1, fake.rulesetWrites())
	assert.Equal(t, existing, fake.ruleset.Rules)
}

func TestReconcileMintWAF_ReadFailureMakesNoWrite(t *testing.T) {
	fake := &fakeCloudflareAPIClient{getRulesetErr: fmt.Errorf("boom")}
	_, err := reconcileMintWAF(context.Background(), fake, "zone-1", testMintHost, WAFEnable)
	require.Error(t, err)
	assert.Equal(t, 0, fake.rulesetWrites())
}

// --- Provisioner integration ---

func newWAFTestProvisioner(t *testing.T, mode WAFMode, fakeCFAPI *fakeCloudflareAPIClient) *Provisioner {
	t.Helper()
	stubWASMBuild(t)
	p := NewProvisioner(Config{
		AccountID:    "abc123",
		WorkerName:   "test-mint",
		DeployMode:   DeployDurable,
		SourceDir:    createFakeWorkerSourceDir(t),
		ZoneID:       "zone-456",
		CustomDomain: testMintHost,
		WAF:          mode,
	}, &fakeWranglerRunner{deployURL: "https://test-mint.test-sub.workers.dev"})
	p.SetCloudflareAPI(fakeCFAPI)
	p.SetWAFAPI(fakeCFAPI)
	return p
}

func TestProvisioner_Provision_NoWAFFlagMakesNoRulesetCalls(t *testing.T) {
	fakeCFAPI := &fakeCloudflareAPIClient{}
	p := newWAFTestProvisioner(t, WAFUnchanged, fakeCFAPI)
	_, err := p.Provision(context.Background())
	require.NoError(t, err)
	assert.Empty(t, fakeCFAPI.rulesetCalls)
	assert.Len(t, fakeCFAPI.attachDomainCalls, 1)
	assert.Equal(t, WAFResult{}, p.WAFResult())
}

func TestProvisioner_Provision_WAFEnableAppliesRulesBeforeAttach(t *testing.T) {
	fakeCFAPI := &fakeCloudflareAPIClient{}
	p := newWAFTestProvisioner(t, WAFEnable, fakeCFAPI)
	_, err := p.Provision(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"get zone-456", "create zone-456"}, fakeCFAPI.rulesetCalls)
	assert.Equal(t, WAFResult{Created: 2}, p.WAFResult())
	assert.Len(t, fakeCFAPI.attachDomainCalls, 1)
}

func TestProvisioner_Provision_WAFDisable(t *testing.T) {
	own := ownRules()
	fakeCFAPI := &fakeCloudflareAPIClient{ruleset: &Ruleset{ID: "rs-9", Rules: rawsOf(t, unrelatedRule, own[0], own[1])}}
	p := newWAFTestProvisioner(t, WAFDisable, fakeCFAPI)
	_, err := p.Provision(context.Background())
	require.NoError(t, err)
	assert.Equal(t, WAFResult{Deleted: 2}, p.WAFResult())
	assert.Equal(t, []string{"get zone-456", "replace zone-456"}, fakeCFAPI.rulesetCalls)
	assert.Equal(t, []RulesetRule{unrelatedRule}, rulesOf(t, fakeCFAPI.ruleset.Rules))
}

func TestProvisioner_Provision_WAFFailureStopsBeforeAttach(t *testing.T) {
	fakeCFAPI := &fakeCloudflareAPIClient{getRulesetErr: &APIError{StatusCode: http.StatusForbidden}}
	p := newWAFTestProvisioner(t, WAFEnable, fakeCFAPI)
	_, err := p.Provision(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reconciling WAF custom rules for mint.example.com")
	assert.Contains(t, err.Error(), "Zone > Zone WAF > Edit")
	assert.Empty(t, fakeCFAPI.attachDomainCalls)
}

// A WAF failure (for example a missing Zone WAF Edit permission) must
// stop the deploy before the Worker is deployed, so it cannot leave a
// partial deployment. That holds for a failure of the single write as
// well as of the read. Durable deploys carry no Config.Secrets (validate
// rejects them), so the test asserts the WAF calls were actually made:
// the failure comes from reconciliation, not from an earlier check.
func TestProvisioner_Provision_WAFFailureStopsBeforeWorkerDeploy(t *testing.T) {
	forbidden := &APIError{StatusCode: http.StatusForbidden}
	cases := map[string]struct {
		fake      *fakeCloudflareAPIClient
		wantCalls []string
	}{
		"read": {
			fake:      &fakeCloudflareAPIClient{getRulesetErr: forbidden},
			wantCalls: []string{"get zone-456"},
		},
		"write": {
			fake: &fakeCloudflareAPIClient{
				ruleset:        &Ruleset{ID: "rs-9"},
				replaceRuleErr: forbidden,
			},
			wantCalls: []string{"get zone-456", "replace zone-456"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			wrangler := &fakeWranglerRunner{deployURL: "https://test-mint.test-sub.workers.dev"}
			p := newWAFTestProvisioner(t, WAFEnable, tc.fake)
			p.wrangler = wrangler
			_, err := p.Provision(context.Background())
			require.Error(t, err)
			assert.ErrorIs(t, err, forbidden)
			assert.Contains(t, err.Error(), "reconciling WAF custom rules for "+testMintHost)
			assert.Equal(t, tc.wantCalls, tc.fake.rulesetCalls)
			assert.Empty(t, wrangler.deployCalls, "the Worker must not be deployed")
			assert.Empty(t, wrangler.secretCalls, "no secret may be uploaded")
			assert.Empty(t, tc.fake.attachDomainCalls)
			assert.Equal(t, WAFResult{}, p.WAFResult())
		})
	}
}

// With WAF enabled and no zone ID in the config, the zone is resolved
// before the WAF reconcile and reused for the custom domain.
func TestProvisioner_Provision_WAFResolvesZoneOnce(t *testing.T) {
	fakeCFAPI := &fakeCloudflareAPIClient{lookupZoneID: "zone-looked-up"}
	p := newWAFTestProvisioner(t, WAFEnable, fakeCFAPI)
	p.cfg.ZoneID = ""
	_, err := p.Provision(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"get zone-looked-up", "create zone-looked-up"}, fakeCFAPI.rulesetCalls)
	assert.Equal(t, WAFResult{Created: 2}, p.WAFResult())
	assert.Len(t, fakeCFAPI.attachDomainCalls, 1)
}

func TestProvisioner_Validate_WAF(t *testing.T) {
	cases := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{
			name: "preview",
			cfg: Config{AccountID: "abc", WorkerName: "test-mint", DeployMode: DeployPreview,
				PreviewAlias: "bt-1", WAF: WAFEnable},
			wantErr: "not supported for preview deploys",
		},
		{
			name:    "no custom domain",
			cfg:     Config{AccountID: "abc", WorkerName: "test-mint", WAF: WAFDisable},
			wantErr: "CustomDomain is required when WAF is set",
		},
		{
			name: "workers.dev",
			cfg: Config{AccountID: "abc", WorkerName: "test-mint", WAF: WAFEnable,
				CustomDomain: "test-mint.acme.workers.dev"},
			wantErr: "not supported for workers.dev hostnames",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeCFAPI := &fakeCloudflareAPIClient{}
			p := NewProvisioner(tc.cfg, &fakeWranglerRunner{})
			p.SetCloudflareAPI(fakeCFAPI)
			_, err := p.Provision(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Empty(t, fakeCFAPI.rulesetCalls)
		})
	}
}

// --- concurrent reconciles ---

// interleavingWAFAPI runs a second operation between the first
// reconcile's read and its write, as a concurrent deploy would.
type interleavingWAFAPI struct {
	*fakeCloudflareAPIClient
	beforeFirstReplace func()
	replaced           bool
}

func (i *interleavingWAFAPI) ReplaceCustomRulesEntrypoint(ctx context.Context, zoneID string, rs *Ruleset, rules []json.RawMessage) error {
	if !i.replaced {
		i.replaced = true
		i.beforeFirstReplace()
	}
	return i.fakeCloudflareAPIClient.ReplaceCustomRulesEntrypoint(ctx, zoneID, rs, rules)
}

// The entry point write has no version precondition, so reconciles for
// different hostnames in the same zone must not overlap: the later PUT
// replaces the whole rules list from its earlier read and silently drops
// the rules the other deploy just wrote. This pins that behavior, which
// is why the administration guide requires serializing --waf/--no-waf
// operations in a zone. Re-running the dropped deploy restores its rules.
func TestReconcileMintWAF_OverlappingReconcilesLoseRules(t *testing.T) {
	const hostA, hostB = "mint-a.example.com", "mint-b.example.com"
	ctx := context.Background()
	fake := &fakeCloudflareAPIClient{ruleset: &Ruleset{ID: "rs-1", Rules: rawsOf(t, unrelatedRule)}}
	api := &interleavingWAFAPI{fakeCloudflareAPIClient: fake}
	api.beforeFirstReplace = func() {
		// Deploy B runs completely inside deploy A's read-to-write window.
		_, err := reconcileMintWAF(ctx, fake, "zone-1", hostB, WAFEnable)
		require.NoError(t, err)
	}

	_, err := reconcileMintWAF(ctx, api, "zone-1", hostA, WAFEnable)
	require.NoError(t, err, "both deploys report success")

	owners := func() (a, b int) {
		for _, r := range rulesOf(t, fake.ruleset.Rules) {
			if _, ok := wafOwnedRuleKey(r, hostA); ok {
				a++
			}
			if _, ok := wafOwnedRuleKey(r, hostB); ok {
				b++
			}
		}
		return a, b
	}
	a, b := owners()
	assert.Equal(t, 2, a)
	assert.Equal(t, 0, b, "deploy B's rules are dropped by the overlapping write")

	// Re-running the dropped deploy after the overlap restores its rules.
	_, err = reconcileMintWAF(ctx, fake, "zone-1", hostB, WAFEnable)
	require.NoError(t, err)
	a, b = owners()
	assert.Equal(t, 2, a)
	assert.Equal(t, 2, b)
}
