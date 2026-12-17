package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"syscall"

	"github.com/cgwalters-forge/runner-bcvk/internal/network"
)

func runSelfTest(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("runner-bcvk self-test", flag.ContinueOnError)
	keeper := fs.String("keeper-image", "", "local container image with sleep")
	image := fs.String("image", "", "bootc VM image with SSH and curl")
	var blocked []netip.Prefix
	fs.Func("block", "extra IPv4 `prefix` to block, such as a local network with public addresses (repeatable)", func(s string) error {
		prefix, err := netip.ParsePrefix(s)
		blocked = append(blocked, prefix)
		return err
	})
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *keeper == "" || *image == "" || fs.NArg() != 0 {
		return errors.New("usage: runner-bcvk self-test --keeper-image IMAGE --image IMAGE [--block PREFIX ...]")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return network.SelfTest(ctx, stdout, *keeper, *image, blocked)
}
