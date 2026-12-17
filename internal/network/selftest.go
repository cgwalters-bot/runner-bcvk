package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"time"
)

const probe = `
set -eu
curl --noproxy '*' -4 -fsS --max-time 20 https://github.com/ -o /dev/null
status=0
curl --noproxy '*' -4 -sS --max-time 5 "$1" -o /dev/null || status=$?
case $status in
  7|28) ;;
  *) echo "private address probe: unexpected curl status $status" >&2; exit 1;;
esac
`

// SelfTest boots one disposable VM and checks a private and a public destination.
func SelfTest(ctx context.Context, stdout io.Writer, keeperImage, vmImage string, extraBlocked []netip.Prefix) (err error) {
	if vmImage == "" || strings.HasPrefix(vmImage, "-") {
		return errors.New("a VM image is required")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	p := New(keeperImage, extraBlocked)
	vmName := p.Name() + "-vm"
	bootAttempted := false
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), setupTimeout)
		defer cancel()
		if bootAttempted {
			if _, e := podman(cleanup, "rm", "--force", "--ignore", vmName); e != nil {
				err = errors.Join(err, e)
				return
			}
		}
		err = errors.Join(err, p.Close(cleanup))
	}()
	if err := p.Ready(ctx); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(stdout, "IPv6 is disabled on the Podman network; IPv6 egress has not been verified."); err != nil {
		return err
	}
	bootAttempted = true
	if _, err := command(ctx, "bcvk", "ephemeral", "run-ssh", "--name", vmName,
		"--network", p.Name(), "--label", labelKey+"=self-test", vmImage, "--", "sh", "-c", probe, "probe", "http://"+p.resolver.String()+"/"); err != nil {
		return fmt.Errorf("running VM network probes: %w", err)
	}
	// A failed connection by itself could mean nothing was listening. The
	// firewall must also have recorded a drop for the probe destination.
	if err := p.checkPrivateDrops(ctx); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "Private address blocked; github.com reachable.")
	return err
}

func (p *Podman) checkPrivateDrops(ctx context.Context) error {
	out, err := nft(ctx, "-j", "list", "counter", "bridge", p.name, "private_v4")
	if err != nil {
		return err
	}
	var result struct {
		Nftables []struct {
			Counter struct {
				Name, Family, Table string
				Packets             uint64
			}
		}
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return fmt.Errorf("reading private-destination counter: %w", err)
	}
	for _, entry := range result.Nftables {
		c := entry.Counter
		if c.Name == "private_v4" && c.Family == "bridge" && c.Table == p.name && c.Packets > 0 {
			return nil
		}
	}
	return errors.New("the VM's private-destination probe did not register a firewall drop")
}
