// Command runner-bcvk previews labels or polls GitHub Actions scale sets with
// zero capacity. See README.md for the network self-test.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
)

func run(args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "self-test" {
		return runSelfTest(args[1:], stdout)
	}
	fs := flag.NewFlagSet("runner-bcvk", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to the JSON configuration file (required)")
	verbose := fs.Bool("verbose", false, "also log each poll")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *configPath == "" || fs.NArg() != 0 {
		return errors.New("usage: runner-bcvk [--verbose] --config FILE")
	}
	data, err := os.ReadFile(*configPath)
	if err != nil {
		return fmt.Errorf("reading configuration: %w", err)
	}
	c, err := parseConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%s: %w", *configPath, err)
	}
	if c.preview {
		for _, size := range c.Sizes {
			if _, err := fmt.Fprintln(stdout, c.ScaleSetName(size)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := c.validateLauncher(); err != nil {
		return fmt.Errorf("%s: configuration: %w", *configPath, err)
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))
	svc, err := newGitHub(c)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return (&Launcher{cfg: c, svc: svc, log: log}).Run(ctx)
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "runner-bcvk:", err)
		}
		os.Exit(2)
	}
}
