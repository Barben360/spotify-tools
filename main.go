package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Barben360/spotify-tools/app"
	"github.com/Barben360/spotify-tools/cli"
)

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := cli.New(ctx)
	errChan := make(chan error, 1)
	go func() {
		errChan <- c.Run(ctx)
	}()
	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errChan:
		exit(err)
	case sig := <-sigChan:
		// Calls in flight are cancelled; the playlist is never left
		// shorter (moves only), at worst partly sorted until the next run.
		fmt.Fprintf(os.Stderr, "Received %s, shutting down (send it again to force)\n", sig)
		cancel()
		select {
		case err := <-errChan:
			exit(err)
		case <-sigChan:
			fmt.Fprintln(os.Stderr, "Forced shutdown")
			os.Exit(130)
		}
	}
}

func exit(err error) {
	if err == nil {
		os.Exit(0)
	}
	var exitCodeErr *app.ExitCodeError
	if errors.As(err, &exitCodeErr) {
		os.Exit(exitCodeErr.Code)
	}
	fmt.Fprintln(os.Stderr, "Error:", err)
	os.Exit(1)
}
