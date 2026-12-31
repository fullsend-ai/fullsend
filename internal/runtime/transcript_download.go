package runtime

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/fullsend-ai/fullsend/internal/sandbox"
)

// Transcript plumbing the Claude, pi and OpenCode extractions share: the
// listing check, the name gate and the redacting download.

// eachListedTranscript walks the NUL-separated output of a `find -print0`
// over dir and calls save with each path that may be downloaded and the
// local name it is saved under, which localName builds from the path. A path
// is passed on only if it is under dir with no ".." and no control character
// (codexValidSessionPath), since the local name and the report line are
// built from it, and only if its local name carries no credential
// (transcriptNameIsSafe). Every other path is reported to rep as a skip.
// Whitespace alone (a trailing newline after the last NUL) names no file and
// is not counted as a skip.
func eachListedTranscript(rep *transcriptReport, findOutput, dir string,
	localName func(remotePath string) string, save func(remotePath, localName string),
) {
	for remotePath := range strings.SplitSeq(findOutput, "\x00") {
		if strings.TrimSpace(remotePath) == "" {
			continue
		}
		if vErr := codexValidSessionPath(dir, remotePath); vErr != nil {
			rep.skip("Skipping transcript (path rejected): %s",
				logSafeError{fmt.Errorf("%s: %w", redactSummary(remotePath), vErr)})
			continue
		}
		name := localName(remotePath)
		if !transcriptNameIsSafe(name) {
			rep.skip("Skipping transcript (the name carries a secret): %s", pathForLog(redactSummary(name)))
			continue
		}
		save(remotePath, name)
	}
}

// transcriptNameIsSafe reports whether a local transcript name can be saved
// and printed as is. A name whose redaction would change it carries a
// credential the agent chose, and the artifact name and the report line would
// leak it, so such a transcript is not kept.
func transcriptNameIsSafe(name string) bool { return redactSummary(name) == name }

// downloadRedactedTranscript downloads a JSONL transcript to localPath and
// redacts it (codexRedactFile) before it gets there, as downloadRedactedDebugLog
// does for debug logs. Transcripts carry raw tool output and are uploaded as
// run artifacts whether or not the post-agent output scan runs. A transcript
// that cannot be redacted is not kept.
func downloadRedactedTranscript(sandboxName, remotePath, localPath string) error {
	return downloadRedactedTranscriptWith(sandbox.DownloadFile, sandboxName, remotePath, localPath)
}

// downloadRedactedTranscriptWith is downloadRedactedTranscript with the
// download step passed in, so a test can stand in for the sandbox. The
// returned error is plain: it names files the agent chose, so a caller that
// prints it wraps it in logSafeError, once.
func downloadRedactedTranscriptWith(download downloadFunc, sandboxName, remotePath, localPath string) error {
	return downloadSingleRegularFile(download, sandboxName, remotePath, localPath, func(path string) error {
		if err := codexRedactFile(path); err != nil {
			return fmt.Errorf("redacting %s: %w", filepath.Base(remotePath), err)
		}
		return nil
	})
}
