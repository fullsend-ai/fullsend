package cf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// WAF credentials.
//
// The zone WAF custom rules need a Zone > Zone WAF > Edit credential,
// which a wrangler OAuth login does not carry. So every WAF operation
// runs through the cf CLI and never uses the wrangler token.
//
// Why the cf CLI rather than direct REST calls: the OAuth token that a
// cf login obtains is the only way to get a Zone WAF Edit credential
// without asking the operator to create an API token by hand. Unlike
// wrangler, cf does not expose that token for direct API use, so the
// mint cannot read it and call the Rulesets API itself. Running cf
// commands lets cf attach its own OAuth token. The credential only
// decides which identity cf uses:
//
//   - CLOUDFLARE_API_TOKEN, when set: cf reads it from its inherited
//     environment and prefers it over its saved profile. The mint never
//     passes it in argv, prints it, or copies it elsewhere.
//   - Otherwise the cf CLI's authenticated profile (`cf auth login`):
//     the mint runs cf commands and never reads cf's credential files
//     or handles its token.
//
// Ordinary Worker deployment is unaffected and keeps using wrangler.

const (
	// cfCLIBinary is the Cloudflare cf CLI executable.
	cfCLIBinary = "cf"

	// cfCLIInstallGuidance tells the operator how to get the cf CLI.
	cfCLIInstallGuidance = "install it with 'npm install -g cf' (see https://developers.cloudflare.com/cf/get-started/), " +
		"then run 'cf auth login'"

	// cfCLILoginGuidance tells the operator how to authenticate cf.
	cfCLILoginGuidance = "run 'cf auth login' to sign in, making sure to grant Zone > Zone WAF > Edit, then retry"
)

// cfCLILookPathFn locates the cf executable on PATH. Override in tests
// to simulate cf being installed or missing without a real installation.
var cfCLILookPathFn = exec.LookPath

// cfCLIRunFn runs one cf command and returns its stdout and stderr.
// Override in tests to return canned cf output without running a real
// cf binary.
var cfCLIRunFn = runCFCLI

// runCFCLI runs the cf CLI with args (no shell) and returns its stdout
// and stderr. The command inherits the environment, so cf sees
// CLOUDFLARE_API_TOKEN itself; the mint does not pass it on.
func runCFCLI(ctx context.Context, args ...string) (stdout, stderr []byte, err error) {
	path, err := cfCLILookPathFn(cfCLIBinary)
	if err != nil {
		return nil, nil, errCFCLIMissing()
	}
	cmd := exec.CommandContext(ctx, path, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.Bytes(), errBuf.Bytes(), err
}

// ErrCFCLIMissing is wrapped by the error returned when the cf CLI is not installed.
var ErrCFCLIMissing = errors.New("cf CLI not installed")

func errCFCLIMissing() error {
	return fmt.Errorf("%w: the cf CLI is required for --waf/--no-waf, but %q was not found on PATH: %s",
		ErrCFCLIMissing, cfCLIBinary, cfCLIInstallGuidance)
}

// WAFTokenOverride reports whether CLOUDFLARE_API_TOKEN is set. WAF
// calls still run through cf; the variable only makes cf use that token
// instead of its saved profile.
func WAFTokenOverride() bool {
	return os.Getenv("CLOUDFLARE_API_TOKEN") != ""
}

// NewWAFClient returns the Rulesets client for WAF operations. It
// always runs the cf CLI, whichever credential cf uses, and never uses
// the wrangler OAuth token.
func NewWAFClient() WAFRulesetsAPI {
	return NewCFCLIRulesetsClient()
}

// CheckWAFAuth verifies, before anything is deployed, that WAF
// operations can run. It always requires the cf CLI on PATH. With
// CLOUDFLARE_API_TOKEN set, cf uses that token, so no saved login is
// needed and the token itself is validated by the first WAF read or
// write. Otherwise it requires a logged-in cf profile (`cf auth whoami`)
// and returns guidance to run `cf auth login` when there is none.
//
// Whether the credential carries the Zone WAF Edit scope can only be
// proven by a write, so the deploy runs the WAF reconcile before any
// other change (see Provisioner.Provision); a 403 there stops the deploy
// with the permission hint.
func CheckWAFAuth(ctx context.Context) error {
	if _, err := cfCLILookPathFn(cfCLIBinary); err != nil {
		return errCFCLIMissing()
	}
	if WAFTokenOverride() {
		return nil
	}
	_, stderr, err := cfCLIRunFn(ctx, "auth", "whoami")
	if err != nil {
		return fmt.Errorf("the cf CLI is not logged in (CLOUDFLARE_API_TOKEN is not set): %s%s",
			cfCLILoginGuidance, cfErrorDetail(stderr))
	}
	return nil
}

// credentialPattern matches credential-looking values (authorization
// headers, token assignments) in cf output so they are never echoed.
var credentialPattern = regexp.MustCompile(`(?i)\b(bearer|authorization|api[_-]?token|api[_-]?key|access[_-]?token|refresh[_-]?token|token)\b(["']?\s*[:=]?\s*["']?)[A-Za-z0-9._~+/=-]{16,}`)

// redactCredentials removes credential values from s: known Cloudflare
// credential environment variables, and anything credential-shaped.
func redactCredentials(s string) string {
	for _, name := range []string{"CLOUDFLARE_API_TOKEN", "CLOUDFLARE_API_KEY"} {
		if v := os.Getenv(name); len(v) >= 8 {
			s = strings.ReplaceAll(s, v, "[REDACTED]")
		}
	}
	return credentialPattern.ReplaceAllString(s, "$1$2[REDACTED]")
}

// cfErrorDetail formats cf's stderr as a redacted, truncated suffix for
// an error message.
func cfErrorDetail(stderr []byte) string {
	detail := strings.TrimSpace(redactCredentials(string(stderr)))
	if detail == "" {
		return ""
	}
	return ": " + truncateErrorBody(detail)
}

// CFCLIRulesetsClient implements WAFRulesetsAPI by running cf CLI
// commands. cf authenticates with CLOUDFLARE_API_TOKEN when set and
// otherwise with the operator's saved profile. The client never reads
// cf's credential files and never handles a token.
//
// The cf commands are generated from Cloudflare's API schema. They are
// built by the cfRulesets*Args functions below, the one place to adjust
// if the cf CLI's command names change. The commands, positional
// arguments and flags they use are checked against metadata recorded
// from a pinned cf release (testdata/cf-1.4.0-commands.json).
type CFCLIRulesetsClient struct{}

// NewCFCLIRulesetsClient creates a client that runs the cf CLI.
func NewCFCLIRulesetsClient() *CFCLIRulesetsClient {
	return &CFCLIRulesetsClient{}
}

// cfRulesetsGetArgs builds `cf rulesets entrypoint get <phase> --zone=<id>`,
// which reads the zone's entry point ruleset for the WAF custom rules
// phase. Values are passed as --flag=value so an ID can never be parsed
// as a separate flag.
func cfRulesetsGetArgs(zoneID string) []string {
	return []string{"rulesets", "entrypoint", "get", customRulesPhase, "--zone=" + zoneID}
}

// cfRulesetsReplaceArgs builds `cf rulesets entrypoint replace <phase>
// --zone=<id> --body=<json>`: one PUT of the entry point, replacing the
// entire rules list. --body sends the JSON as is, so each rule's raw
// fields reach the API untouched.
func cfRulesetsReplaceArgs(zoneID string, body any) ([]string, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshaling request body: %w", err)
	}
	return []string{"rulesets", "entrypoint", "replace", customRulesPhase, "--zone=" + zoneID, "--body=" + string(data)}, nil
}

// cfRulesetsCreateArgs builds `cf rulesets create --zone=<id>
// --body=<json>`, the one request that creates a zone's entry point
// ruleset when none exists.
func cfRulesetsCreateArgs(zoneID string, body any) ([]string, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshaling request body: %w", err)
	}
	return []string{"rulesets", "create", "--zone=" + zoneID, "--body=" + string(data)}, nil
}

// run executes one cf command and returns stdout. Failures are
// classified into *APIError (so wrapWAFError and the 404 handling work
// as for the REST client) or an authentication error with login
// guidance. cf's output is redacted before it reaches an error.
func (c *CFCLIRulesetsClient) run(ctx context.Context, args []string) ([]byte, error) {
	stdout, stderr, err := cfCLIRunFn(ctx, args...)
	if err == nil {
		return stdout, nil
	}
	if errors.Is(err, ErrCFCLIMissing) {
		return nil, err
	}
	return nil, classifyCFCLIError(stderr)
}

// classifyCFCLIError maps a failed cf invocation to an error. Permission
// problems become a 403 *APIError and a missing resource a 404, so the
// reconcile treats them like the REST client's responses. Anything about
// being logged out gets the `cf auth login` guidance.
func classifyCFCLIError(stderr []byte) error {
	msg := strings.ToLower(string(stderr))
	body := truncateErrorBody(strings.TrimSpace(redactCredentials(string(stderr))))
	switch {
	case containsAny(msg, "403", "forbidden", "permission", "not authorized", "insufficient", "authentication error"):
		return &APIError{StatusCode: http.StatusForbidden, Body: body}
	case containsAny(msg, "401", "unauthenticated", "not logged in", "not authenticated", "auth login", "expired"):
		return fmt.Errorf("the cf CLI is not logged in or its session expired: %s%s", cfCLILoginGuidance, cfErrorDetail(stderr))
	case isCFAPINotFound(stderr):
		return &APIError{StatusCode: http.StatusNotFound, Body: body}
	}
	return fmt.Errorf("cf CLI command failed%s", cfErrorDetail(stderr))
}

// cfAPINotFoundLine matches a line that is only an HTTP 404 status, as
// cf prints it for an API response ("404 Not Found", "Error: 404 Not
// Found", "HTTP 404 Not Found"). The status must open the line, so
// incidental "404" or "not found" elsewhere in diagnostic text, such as
// an unknown subcommand or a missing local file, does not match.
var cfAPINotFoundLine = regexp.MustCompile(`(?im)^\s*(?:error:\s*)?(?:http\s+)?404(?:\s+not\s+found)?\s*$`)

// isCFAPINotFound reports whether cf's stderr carries a Cloudflare API
// 404 response: either a line that is just the 404 status, or a JSON
// object whose top-level or nested error status is 404. Everything else,
// including other "not found" text, is not treated as an absent resource,
// so the caller keeps the failure as an error.
func isCFAPINotFound(stderr []byte) bool {
	text := strings.TrimSpace(string(stderr))
	if cfAPINotFoundLine.MatchString(text) {
		return true
	}
	var obj struct {
		Status int             `json:"status"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(text), &obj) != nil {
		return false
	}
	if obj.Status == http.StatusNotFound {
		return true
	}
	var apiErr struct {
		Status int `json:"status"`
	}
	return json.Unmarshal(obj.Error, &apiErr) == nil && apiErr.Status == http.StatusNotFound
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// GetCustomRulesEntrypoint reads the WAF custom rules entry point. A
// not-found result means the zone has none yet and returns nil.
func (c *CFCLIRulesetsClient) GetCustomRulesEntrypoint(ctx context.Context, zoneID string) (*Ruleset, error) {
	out, err := c.run(ctx, cfRulesetsGetArgs(zoneID))
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("reading WAF custom rules entry point: %w", err)
	}
	rs, err := parseCFRuleset(out)
	if err != nil {
		return nil, fmt.Errorf("parsing WAF custom rules entry point from cf: %w", err)
	}
	if rs.ID == "" {
		return nil, fmt.Errorf("reading WAF custom rules entry point: cf output has no ruleset ID")
	}
	return rs, nil
}

// parseCFRuleset accepts either the Cloudflare API envelope
// ({"result": {...}}) or a bare ruleset object.
func parseCFRuleset(out []byte) (*Ruleset, error) {
	var env struct {
		Result *Ruleset `json:"result"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return nil, err
	}
	if env.Result != nil {
		return env.Result, nil
	}
	var rs Ruleset
	if err := json.Unmarshal(out, &rs); err != nil {
		return nil, err
	}
	return &rs, nil
}

// CreateCustomRulesEntrypoint creates the WAF custom rules entry point.
func (c *CFCLIRulesetsClient) CreateCustomRulesEntrypoint(ctx context.Context, zoneID string, rules []json.RawMessage) error {
	args, err := cfRulesetsCreateArgs(zoneID, newCreateEntrypointBody(rules))
	if err != nil {
		return err
	}
	if _, err := c.run(ctx, args); err != nil {
		return fmt.Errorf("creating WAF custom rules entry point: %w", err)
	}
	return nil
}

// ReplaceCustomRulesEntrypoint replaces the entry point's rules in one
// cf invocation (one PUT).
func (c *CFCLIRulesetsClient) ReplaceCustomRulesEntrypoint(ctx context.Context, zoneID string, rs *Ruleset, rules []json.RawMessage) error {
	args, err := cfRulesetsReplaceArgs(zoneID, newRulesetWriteBody(rs, rules))
	if err != nil {
		return err
	}
	if _, err := c.run(ctx, args); err != nil {
		return fmt.Errorf("replacing WAF custom rules: %w", err)
	}
	return nil
}
