package binary

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
)

// GzipFile writes a gzip-compressed copy of src to dst.
//
// The vendored binary is committed compressed (.fullsend/bin/fullsend.gz)
// because GitHub's Git blob API rejects a single request above roughly
// 40 MB raw ("422 Sorry, your input was too large to process"), and the
// stripped linux/amd64 executable has grown to that size (#7581, #10287).
// gzip roughly thirds it.
//
// The output is deterministic: the gzip header carries no file name or
// modification time, so an unchanged binary yields an unchanged blob and a
// re-vendor does not commit a spurious change.
func GzipFile(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("opening %s: %w", src, err)
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("creating %s: %w", dst, err)
	}
	defer func() {
		if cerr := out.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing %s: %w", dst, cerr)
		}
	}()

	zw, err := gzip.NewWriterLevel(out, gzip.BestCompression)
	if err != nil {
		return fmt.Errorf("creating gzip writer: %w", err)
	}
	if _, err := io.Copy(zw, in); err != nil {
		return fmt.Errorf("compressing %s: %w", src, err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("finishing gzip stream for %s: %w", dst, err)
	}
	return nil
}
