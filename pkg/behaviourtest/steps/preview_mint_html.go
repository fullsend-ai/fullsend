package steps

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/behaviourfail"
)

// A preview mint is a short-lived Cloudflare Worker on *.workers.dev that
// each behaviour run deploys. Cloudflare sometimes answers for the Worker
// with its own HTML error page and a 5xx status instead of a response from
// the Worker (#10471). The mint status and mint probe steps report such a
// page by HTTP status, Cloudflare error code and Ray ID, and mark the
// failure infrastructure, so the run gets its one retry. Only a page that
// carries a Cloudflare error code counts: every response on *.workers.dev
// passes through Cloudflare, so neither HTML nor a Ray ID alone tells
// Cloudflare's page from the Worker's own. A JSON response from the
// Worker, an HTML 5xx without a Cloudflare error code, any 4xx, and a
// missing header on a 2xx response stay scenario failures, so a real
// regression in the mint still fails the run.

// previewMintHTML5xxReason is the behaviourfail reason of a Cloudflare
// HTML 5xx from a preview mint.
const previewMintHTML5xxReason = "preview mint answered a Cloudflare HTML 5xx"

// previewMintHostSuffix is the domain Cloudflare serves preview Workers on.
const previewMintHostSuffix = ".workers.dev"

// mintStatusHTML5xx matches the CLI's report of a Cloudflare HTML 5xx from
// /v1/status: mintclient summarizes the page as "HTML error page
// (Cloudflare Error NNNN, ...)" when it finds the page's error code.
var mintStatusHTML5xx = regexp.MustCompile(`status endpoint returned HTTP 5\d\d: HTML error page \(Cloudflare Error \d{3,4}\b`)

// cloudflareErrorSummary matches the mint probe's summary of an HTML page
// that carries a Cloudflare error code (html_error in
// mint_probe_workflow.yml).
var cloudflareErrorSummary = regexp.MustCompile(`^Cloudflare Error \d{3,4}\b`)

// isPreviewMintURL reports whether mintURL is a Worker on *.workers.dev.
func isPreviewMintURL(mintURL string) bool {
	u, err := url.Parse(strings.TrimSpace(mintURL))
	if err != nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(u.Hostname()), previewMintHostSuffix)
}

// markPreviewMintHTML5xx marks err infrastructure when html5xx reports a
// Cloudflare HTML 5xx and mintURL is a preview mint. Any other err is
// returned unchanged, and a nil err stays nil.
func markPreviewMintHTML5xx(err error, mintURL string, html5xx bool) error {
	if err == nil || !html5xx || !isPreviewMintURL(mintURL) {
		return err
	}
	return behaviourfail.Mark(err, previewMintHTML5xxReason)
}
