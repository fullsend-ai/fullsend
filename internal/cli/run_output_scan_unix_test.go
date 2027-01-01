//go:build unix

package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/fullsend-ai/fullsend/internal/ui"
)

func TestScanOutputFilesFIFO(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "output.pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	err := scanOutputFilesWithOptions(dir, "trace", "quiet", ui.New(&log), outputScanOptions{
		read: func(string, int64) ([]byte, error) {
			t.Fatal("the scanner must not open a named pipe for reading")
			return nil, nil
		},
	})
	var scan *outputScanError
	if !errors.As(err, &scan) || scan.files != 1 || !scan.failedOn(pipe) || errors.Is(err, errUncontainedOutput) {
		t.Errorf("scan error = %v, want one contained failure for the FIFO", err)
	}
	if got := log.String(); !strings.Contains(got, "Could not read 1 output file(s)") || strings.Contains(got, filepath.Base(pipe)) {
		t.Errorf("scan log = %q, want an unreadable count without the filename", got)
	}
	if _, err := os.Lstat(pipe); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("FIFO lstat error = %v, want it removed", err)
	}
}
