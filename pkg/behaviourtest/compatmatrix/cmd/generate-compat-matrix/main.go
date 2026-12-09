// Command generate-compat-matrix writes the platform compatibility page
// (docs/reference/platform-compatibility.md) from the behaviour feature
// files and driver metadata. Run it from the repository root with
// `make generate-compat-matrix`.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/compatmatrix"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "generate-compat-matrix:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	fsFlags := flag.NewFlagSet("generate-compat-matrix", flag.ContinueOnError)
	fsFlags.SetOutput(stdout)
	root := fsFlags.String("root", ".", "repository root")
	out := fsFlags.String("out", "", "output file (default <root>/"+compatmatrix.DocPath+")")
	if err := fsFlags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fsFlags.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %v", fsFlags.Args())
	}
	if *out == "" {
		*out = filepath.Join(*root, compatmatrix.DocPath)
	}

	page, err := compatmatrix.Generate(os.DirFS(*root))
	if err != nil {
		return err
	}
	if err := os.WriteFile(*out, page, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", *out, err)
	}
	fmt.Fprintf(stdout, "wrote %s\n", *out)
	return nil
}
