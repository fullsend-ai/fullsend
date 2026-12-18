// Command forgejo-local manages the persistent local Forgejo and Forgejo
// Runner stack that ENVIRONMENT=forgejo-ext behaviour runs connect to.
// The forgejo-local-* Make targets run it; see
// docs/guides/dev/behaviour-drivers.md#local-forgejo-ext-stack.
//
//	forgejo-local [--state-dir DIR] [--port N] up|down|reset
//
// up starts or restarts the stack on its kept state and waits until it
// is ready, seeding it the first time; down stops it and keeps its state;
// reset removes the state and seeds a fresh stack. The stack runs on the
// Docker or Podman engine selected by DOCKER_HOST, CONTAINER_HOST, or the
// default sockets.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/fullsend-ai/fullsend/pkg/behaviourtest/drivers/install/forgejostack"
)

// timeout bounds a whole command: image pulls, readiness, and seeding.
const timeout = 20 * time.Minute

func main() {
	stateDir := flag.String("state-dir", ".forgejo-local", "directory of the stack's state and generated credentials (keep it out of git)")
	port := flag.Int("port", forgejostack.LocalPort, "loopback port of the stack's Forgejo")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: %s [flags] up|down|reset\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	logger := log.New(os.Stderr, "", log.LstdFlags)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := run(ctx, flag.Arg(0), *stateDir, *port, logger.Printf); err != nil {
		logger.Printf("forgejo-local %s: %v", flag.Arg(0), err)
		cancel()
		os.Exit(1)
	}
}

func run(ctx context.Context, command, stateDir string, port int, logf func(string, ...any)) error {
	if command != "up" && command != "down" && command != "reset" {
		return fmt.Errorf("unknown command %q (want up, down, or reset)", command)
	}
	socket, err := forgejostack.ResolveSocket(os.Getenv, forgejostack.SocketExists)
	if err != nil {
		return err
	}
	logf("forgejo-local: using container engine socket %s", socket)
	cfg := forgejostack.LocalConfig{
		Engine:     forgejostack.NewSocketEngine(socket),
		SocketPath: socket,
		StateDir:   stateDir,
		Port:       port,
		Logf:       logf,
	}
	var st *forgejostack.LocalState
	switch command {
	case "up":
		st, err = forgejostack.LocalUp(ctx, cfg)
	case "down":
		return forgejostack.LocalDown(ctx, cfg)
	default:
		st, err = forgejostack.LocalReset(ctx, cfg)
	}
	if err != nil {
		return err
	}
	logf("forgejo-local: Forgejo %s at %s; workflow host %s, consumer %s; credentials and forgejo-ext settings in %s",
		forgejostack.ForgejoVersion, st.URL, st.WorkflowHostRepo, st.ConsumerRepo, stateDir)
	return nil
}
