package cf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// WAFMode selects what a durable deploy does with the mint's zone WAF
// custom rules.
type WAFMode int

const (
	// WAFUnchanged leaves the zone's WAF custom rules untouched. No
	// Rulesets API call is made.
	WAFUnchanged WAFMode = iota
	// WAFEnable creates or reconciles the mint-owned WAF custom rules
	// for the custom domain (mint deploy --waf).
	WAFEnable
	// WAFDisable removes the mint-owned WAF custom rules for the custom
	// domain (mint deploy --no-waf).
	WAFDisable
)

// wafMarkerPrefix starts the description of every WAF custom rule the
// mint owns. The full marker is "<prefix><hostname>:<key>", so rules
// are owned per hostname and per rule key; rules without the marker,
// or with another hostname's marker, are never changed.
const wafMarkerPrefix = "fullsend-mint-waf:"

// wafRuleDescriptionSuffix follows the marker in a rule description so
// the rule's origin is visible in the Cloudflare dashboard.
const wafRuleDescriptionSuffix = " (managed by fullsend mint deploy --waf)"

// Mint routes and methods allowed through the WAF. They mirror the Go
// handler's routing (internal/mintcore/handler.go ServeHTTP and
// bot_role.go): GET /health and GET /v1/status, POST /v1/token, POST /
// (token alias) and POST /v1/bot-role. Keep them in sync: a route
// missing here is blocked at the edge before the Worker sees it.
const (
	wafAllowedGETPaths  = `{"/health" "/v1/status"}`
	wafAllowedPOSTPaths = `{"/" "/v1/token" "/v1/bot-role"}`
)

// wafRuleKey names one mint-owned WAF custom rule.
type wafRuleKey string

const (
	wafRuleMethodPath  wafRuleKey = "method-path"
	wafRuleContentType wafRuleKey = "content-type"
)

// MintWAFRules returns the WAF custom rules the mint owns for hostname,
// in a fixed order. Each rule is scoped to the hostname and blocks
// requests the mint never serves:
//
//   - method-path: any request other than GET /health, GET /v1/status,
//     POST /, POST /v1/token or POST /v1/bot-role.
//   - content-type: a POST whose Content-Type is not application/json
//     (every mint client sends JSON).
//
// The expressions use only fields, functions and operators available on
// the Cloudflare Free plan: http.host, http.request.method,
// http.request.uri.path and http.request.headers with lower(), any(),
// eq, in and contains. They do not use the regex "matches" operator or
// request body fields such as http.request.body.size (Enterprise only).
// There is deliberately no body-size rule: the only Free-plan signal is
// the client-supplied Content-Length header, which a client can omit or
// misstate, so the Worker remains responsible for body-size limits.
func MintWAFRules(hostname string) []RulesetRule {
	host := strings.ToLower(hostname)
	hostMatch := fmt.Sprintf(`lower(http.host) eq "%s"`, host)
	return []RulesetRule{
		{
			Action: "block",
			Expression: fmt.Sprintf(
				`(%s) and not ((http.request.method eq "GET" and http.request.uri.path in %s) or (http.request.method eq "POST" and http.request.uri.path in %s))`,
				hostMatch, wafAllowedGETPaths, wafAllowedPOSTPaths),
			Description: wafRuleMarker(host, wafRuleMethodPath) + wafRuleDescriptionSuffix,
			Enabled:     true,
		},
		{
			Action: "block",
			Expression: fmt.Sprintf(
				`(%s) and http.request.method eq "POST" and not any(lower(http.request.headers["content-type"][*])[*] contains "application/json")`,
				hostMatch),
			Description: wafRuleMarker(host, wafRuleContentType) + wafRuleDescriptionSuffix,
			Enabled:     true,
		},
	}
}

// wafRuleMarker returns the ownership marker for one mint rule.
func wafRuleMarker(host string, key wafRuleKey) string {
	return wafMarkerPrefix + host + ":" + string(key)
}

// wafOwnedRuleKey reports whether rule is a mint-owned rule for host and,
// if so, returns its rule key. Hostnames contain no ":" or spaces, so the
// marker parses unambiguously.
func wafOwnedRuleKey(rule RulesetRule, host string) (wafRuleKey, bool) {
	prefix := wafMarkerPrefix + host + ":"
	if !strings.HasPrefix(rule.Description, prefix) {
		return "", false
	}
	key := strings.TrimPrefix(rule.Description, prefix)
	if i := strings.IndexByte(key, ' '); i >= 0 {
		key = key[:i]
	}
	return wafRuleKey(key), true
}

// sameWAFRule reports whether an existing rule already matches the
// desired one in every field the mint manages.
func sameWAFRule(existing, desired RulesetRule) bool {
	return existing.Action == desired.Action &&
		existing.Expression == desired.Expression &&
		existing.Description == desired.Description &&
		existing.Enabled == desired.Enabled
}

// WAFResult counts the WAF custom rule changes a reconcile made. The
// changes are written in one request. When Cloudflare confirmed it
// rejected the write, nothing changed and the counts are zero. When the
// write failed with an unknown outcome (Indeterminate), the counts are
// the planned changes, which may or may not have been applied.
type WAFResult struct {
	Created   int
	Updated   int
	Deleted   int
	Unchanged int
	// Indeterminate is set when the write failed without a confirmed
	// rejection (a lost response, a cancelled or failed cf subprocess),
	// so Cloudflare may have committed it. Created, Updated and Deleted
	// then count the planned changes, not confirmed ones.
	Indeterminate bool
}

// wafWriteRejected reports whether err proves Cloudflare rejected the
// write, so nothing was committed: an HTTP 4xx response, other than a
// request timeout. Any other failure (a transport error, a failed or
// cancelled cf subprocess, a 5xx) may follow a committed write.
func wafWriteRejected(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) &&
		apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 &&
		apiErr.StatusCode != http.StatusRequestTimeout
}

// wafWriteFailure builds the result and error for a failed write.
// planned holds the changes the write would have made.
func wafWriteFailure(planned WAFResult, err error) (WAFResult, error) {
	err = wrapWAFError(err)
	if wafWriteRejected(err) {
		return WAFResult{}, err
	}
	planned.Indeterminate = true
	return planned, fmt.Errorf("%w; the write's outcome is unknown, so the WAF changes may have been applied: re-run the same command to check and converge", err)
}

// wafTokenPermissionHint is appended to 403 errors from the Rulesets
// API so the operator knows which permission to grant.
const wafTokenPermissionHint = "the credential needs the Zone > Zone WAF > Edit permission for the custom domain's zone " +
	"(run 'cf auth login' and grant it, or set CLOUDFLARE_API_TOKEN to a token that has it; wrangler login tokens are not used for WAF)"

// wrapWAFError adds the required token permission to a 403 from the
// Rulesets API.
func wrapWAFError(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w; %s", err, wafTokenPermissionHint)
	}
	return err
}

// reconcileMintWAF applies mode to the mint-owned WAF custom rules for
// hostname in zoneID. WAFEnable converges the owned rules to
// MintWAFRules (removing duplicates and rules with unknown keys, adding
// missing rules, updating drifted ones). WAFDisable removes every owned
// rule. Rules not owned by hostname are kept unchanged, as raw JSON.
//
// A reconcile is one ruleset write: it reads the entry point, merges the
// changes in memory (mergeMintWAFRules) and submits the complete rules
// list in a single PUT (or a single create when the zone has no entry
// point). No write is made when nothing changes. The PUT creates one new
// ruleset version, so it applies whole or not at all. A confirmed
// rejection (an HTTP 4xx response) leaves the previous version in place
// and the result is zero. Any other write failure has an unknown
// outcome, because Cloudflare can commit the write before the response
// is lost or the cf subprocess is cancelled: the result then holds the
// planned counts with Indeterminate set, and the error says so.
//
// Cloudflare's Rulesets API has no conditional write for this PUT (no
// If-Match header or version precondition on the request), so a rule
// added by someone else between the read and the write is overwritten.
// The same applies to a concurrent reconcile for another hostname in
// the same zone, so such operations must be serialized (see
// TestReconcileMintWAF_OverlappingReconcilesLoseRules). Because the
// merge happens in memory, the window is a single API round trip, but it
// is not closed; see the mint administration guide.
func reconcileMintWAF(ctx context.Context, cfAPI WAFRulesetsAPI, zoneID, hostname string, mode WAFMode) (WAFResult, error) {
	var res WAFResult
	if mode != WAFEnable && mode != WAFDisable {
		return res, nil
	}
	host := strings.ToLower(hostname)
	desired := MintWAFRules(host)

	ruleset, err := cfAPI.GetCustomRulesEntrypoint(ctx, zoneID)
	if err != nil {
		return res, wrapWAFError(err)
	}
	if ruleset == nil {
		if mode == WAFDisable {
			return res, nil
		}
		rules, err := rawWAFRules(desired)
		if err != nil {
			return res, err
		}
		res.Created = len(desired)
		if err := cfAPI.CreateCustomRulesEntrypoint(ctx, zoneID, rules); err != nil {
			return wafWriteFailure(res, err)
		}
		return res, nil
	}

	merged, res, err := mergeMintWAFRules(ruleset.Rules, host, desired, mode)
	if err != nil {
		return WAFResult{}, err
	}
	if res.Created+res.Updated+res.Deleted == 0 {
		return res, nil
	}
	if err := cfAPI.ReplaceCustomRulesEntrypoint(ctx, zoneID, ruleset, merged); err != nil {
		return wafWriteFailure(res, err)
	}
	return res, nil
}

// mergeMintWAFRules computes, in memory, the complete rules list that
// results from applying mode to existing. Rules the mint does not own
// (no marker, or another hostname's marker) are returned byte for byte
// as read, in their original position, including rules this package
// cannot parse. An owned rule that has drifted is rewritten in place:
// only the fields the mint manages change, and every other field of that
// rule (id, ref, ...) is kept. WAFEnable drops duplicates and rules with
// keys no longer in MintWAFRules and appends missing rules; WAFDisable
// drops every owned rule. The result counts the planned changes.
func mergeMintWAFRules(existing []json.RawMessage, host string, desired []RulesetRule, mode WAFMode) ([]json.RawMessage, WAFResult, error) {
	var res WAFResult
	desiredByKey := make(map[wafRuleKey]RulesetRule, len(desired))
	for _, d := range desired {
		key, _ := wafOwnedRuleKey(d, host)
		desiredByKey[key] = d
	}

	merged := make([]json.RawMessage, 0, len(existing)+len(desired))
	seen := make(map[wafRuleKey]bool, len(desired))
	for _, raw := range existing {
		var rule RulesetRule
		key, owned := wafRuleKey(""), false
		if err := json.Unmarshal(raw, &rule); err == nil {
			key, owned = wafOwnedRuleKey(rule, host)
		}
		if !owned {
			merged = append(merged, raw)
			continue
		}
		want, isDesired := desiredByKey[key]
		if mode == WAFDisable || !isDesired || seen[key] {
			res.Deleted++
			continue
		}
		seen[key] = true
		if sameWAFRule(rule, want) {
			merged = append(merged, raw)
			res.Unchanged++
			continue
		}
		updated, err := overlayWAFRule(raw, want)
		if err != nil {
			return nil, WAFResult{}, err
		}
		merged = append(merged, updated)
		res.Updated++
	}
	if mode == WAFDisable {
		return merged, res, nil
	}

	for _, d := range desired {
		key, _ := wafOwnedRuleKey(d, host)
		if seen[key] {
			continue
		}
		raw, err := rawWAFRule(d)
		if err != nil {
			return nil, WAFResult{}, err
		}
		merged = append(merged, raw)
		res.Created++
	}
	return merged, res, nil
}

// wafActionDependentFields are the rule fields whose valid values depend
// on the rule's action (for example Skip's action_parameters).
var wafActionDependentFields = []string{"action_parameters", "logging"}

// overlayWAFRule returns raw with the mint-managed fields set from
// desired and every other field left as it was. When the existing
// action differs from the desired one, the action-dependent fields
// (action_parameters, logging) are dropped: they belong to the old
// action and Cloudflare would reject them on the desired action.
func overlayWAFRule(raw json.RawMessage, desired RulesetRule) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("parsing existing WAF custom rule: %w", err)
	}
	var oldAction string
	if a, ok := fields["action"]; ok {
		_ = json.Unmarshal(a, &oldAction)
	}
	if oldAction != desired.Action {
		for _, name := range wafActionDependentFields {
			delete(fields, name)
		}
	}
	for name, value := range map[string]any{
		"action":      desired.Action,
		"expression":  desired.Expression,
		"description": desired.Description,
		"enabled":     desired.Enabled,
	} {
		b, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("encoding WAF custom rule field %s: %w", name, err)
		}
		fields[name] = b
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encoding WAF custom rule: %w", err)
	}
	return out, nil
}

// rawWAFRule encodes a mint rule for a write. The rule's ID is dropped:
// a new rule gets its ID from Cloudflare.
func rawWAFRule(rule RulesetRule) (json.RawMessage, error) {
	rule.ID = ""
	raw, err := json.Marshal(rule)
	if err != nil {
		return nil, fmt.Errorf("encoding WAF custom rule: %w", err)
	}
	return raw, nil
}

func rawWAFRules(rules []RulesetRule) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(rules))
	for _, r := range rules {
		raw, err := rawWAFRule(r)
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return out, nil
}

// IsWorkersDevHostname reports whether hostname is under workers.dev,
// where the account does not own the zone and WAF rules cannot apply.
func IsWorkersDevHostname(hostname string) bool {
	h := strings.ToLower(strings.TrimSuffix(hostname, "."))
	return h == "workers.dev" || strings.HasSuffix(h, ".workers.dev")
}
