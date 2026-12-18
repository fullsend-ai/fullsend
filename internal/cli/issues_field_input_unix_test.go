//go:build unix

package cli

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestIssueFieldFileStalledFIFO(t *testing.T) {
	for _, tc := range []struct {
		name    string
		partial bool
		want    error
	}{
		{name: "no writer", want: context.DeadlineExceeded},
		{name: "writer never closes", partial: true, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := makeIssueFieldFIFO(t)
			client, fake := newFieldJiraFake(t)
			var out bytes.Buffer
			cfg := fieldCfg(client, &out)
			cfg.testConfigReader = jiraCreateConfig(t, "PROJ", "PROJ")
			cfg.fieldFiles = []string{"description=" + path}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			readCtx := ctx
			if !tc.partial {
				var stop context.CancelFunc
				readCtx, stop = context.WithTimeout(ctx, 50*time.Millisecond)
				defer stop()
			}

			done := make(chan error, 1)
			go func() { done <- runIssuesSetFields(readCtx, &cfg) }()
			if tc.partial {
				fd := openIssueFieldFIFOWriter(t, ctx, path)
				defer unix.Close(fd)
				_, err := unix.Write(fd, []byte(`{"type":"doc",`))
				require.NoError(t, err)
				cancel()
			}

			select {
			case err := <-done:
				require.ErrorIs(t, err, tc.want)
				var coded interface{ ExitCode() int }
				assert.NotErrorAs(t, err, &coded)
				assert.Empty(t, fake.FieldState.Requests)
				assert.Empty(t, out.String())
			case <-time.After(3 * time.Second):
				// Release a reader stuck on a blocking open, so a regression
				// does not leave I/O behind after the test exits.
				if fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
					_ = unix.Close(fd)
				}
				t.Fatal("field input did not stop")
			}
		})
	}
}

func TestIssueFieldFileReadsFIFO(t *testing.T) {
	path := makeIssueFieldFIFO(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const doc = `{"version":1,"type":"doc","content":[]}`
	done := make(chan error, 1)
	go func() {
		docs, err := readIssueFieldFiles(ctx, []string{"description=" + path})
		if err == nil && string(docs["description"]) != doc {
			err = fmt.Errorf("unexpected document: %s", docs["description"])
		}
		done <- err
	}()
	fd := openIssueFieldFIFOWriter(t, ctx, path)
	_, err := unix.Write(fd, []byte(doc))
	_ = unix.Close(fd)
	require.NoError(t, err)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("field input did not finish")
	}
}

func makeIssueFieldFIFO(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "input.fifo")
	require.NoError(t, unix.Mkfifo(path, 0o600))
	return path
}

func openIssueFieldFIFOWriter(t *testing.T, ctx context.Context, path string) int {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err == nil {
			return fd
		}
		require.ErrorIs(t, err, unix.ENXIO)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("no reader opened the FIFO")
		}
	}
}
