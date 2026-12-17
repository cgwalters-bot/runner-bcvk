// Package network prepares the dedicated rootless Podman network for VMs.
package network

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Network is the podman network VMs attach to, with the host's private destinations blocked from outside the VM.
type Network interface {
	// Ready loads the rules and reads them back. An error means no VM may boot.
	Ready(ctx context.Context) error
	// Name is the podman network to attach a VM to.
	Name() string
	// Close removes the keeper, the network and then its rules. Stop all
	// VMs using the network first.
	Close(ctx context.Context) error
}

const setupTimeout = time.Minute

// labelKey marks every container, network and rule table this package or a
// VM on its network creates; RemoveLeftovers touches nothing without it.
const labelKey = "runner-bcvk"

// VMLabel is the label to give a VM, for RemoveLeftovers to find it.
const VMLabel = labelKey + "=vm"

var (
	bridgeName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,15}$`)
	tableName  = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)
)

type Podman struct {
	name, image string
	extra       []netip.Prefix
	mu          sync.Mutex
	created     bool
	keeper      bool
	resolver    netip.Addr
	hold        *namespaceHold
}

var _ Network = (*Podman)(nil)

// New allocates a name; Ready creates the network and starts its keeper.
// keeperImage must be a local container image with a sleep executable.
// extraBlocked adds IPv4 destinations to block, such as a local network that
// uses public addresses.
func New(keeperImage string, extraBlocked []netip.Prefix) *Podman {
	var id [8]byte
	rand.Read(id[:])
	return &Podman{name: "runner_bcvk_" + hex.EncodeToString(id[:]), image: keeperImage, extra: slices.Clone(extraBlocked)}
}

func (p *Podman) Name() string { return p.name }

func (p *Podman) Ready(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	if p.image == "" {
		return errors.New("a local keeper image is required")
	}
	prefixes, err := blocked(p.extra)
	if err != nil {
		return err
	}
	info, err := checkPodman(ctx)
	if err != nil {
		return err
	}
	if !p.created {
		if _, err := podman(ctx, "network", "create", "--driver=bridge", "--ipv6=false",
			"--label", labelKey+"=network", p.name); err != nil {
			return err
		}
		p.created = true
	}
	bridge, resolver, err := p.inspect(ctx)
	if err != nil {
		return err
	}
	if !p.keeper {
		if _, err := podman(ctx, "create", "--pull=never", "--name", p.name, "--network", p.name,
			"--label", labelKey+"=keeper", "--entrypoint=sleep", "--", p.image, "2147483647"); err != nil {
			return err
		}
		p.keeper = true
	}
	if _, err := podman(ctx, "start", p.name); err != nil {
		return err
	}
	if p.hold == nil || p.hold.exited() {
		p.hold, err = holdNamespace(ctx)
		if err != nil {
			return err
		}
	}
	helper, err := info.checkHelper(ctx)
	if err != nil {
		return err
	}
	if err := info.checkFreshHelper(ctx); err != nil {
		return err
	}
	copied, err := pastaAddresses(info, prefixes)
	if err != nil {
		return err
	}
	prefixes = append(prefixes, copied...)
	host, err := hostAddresses(prefixes)
	if err != nil {
		return err
	}
	prefixes = append(prefixes, host...)
	if err := p.loadAndCheck(ctx, rules(p.name, bridge, resolver, prefixes)); err != nil {
		return err
	}
	// An exited keeper can cause Podman to discard the namespace just checked.
	status, err := podman(ctx, "container", "inspect", "--format", "{{.State.Running}}", p.name)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(status)) != "true" {
		return errors.New("the Podman network keeper is not running")
	}
	current, err := info.checkHelper(ctx)
	if err != nil {
		return err
	}
	if current != helper {
		return errors.New("the Podman network helper changed while checking the VM network rules")
	}
	if p.hold.exited() {
		return errors.New("the Podman network namespace reference exited")
	}
	p.resolver = resolver
	return nil
}

func (p *Podman) inspect(ctx context.Context) (string, netip.Addr, error) {
	var nets []struct {
		Name      string
		Driver    string
		Interface string `json:"network_interface"`
		IPv6      bool   `json:"ipv6_enabled"`
		DNS       bool   `json:"dns_enabled"`
		Subnets   []struct {
			Subnet  netip.Prefix
			Gateway netip.Addr
		}
	}
	out, err := podman(ctx, "network", "inspect", p.name)
	if err != nil {
		return "", netip.Addr{}, err
	}
	if err := json.Unmarshal(out, &nets); err != nil {
		return "", netip.Addr{}, fmt.Errorf("decoding Podman network: %w", err)
	}
	if len(nets) == 1 {
		n := nets[0]
		if n.Name == p.name && n.Driver == "bridge" && bridgeName.MatchString(n.Interface) &&
			!n.IPv6 && n.DNS && len(n.Subnets) == 1 {
			s := n.Subnets[0]
			if s.Gateway.Is4() && s.Gateway.IsPrivate() && s.Subnet.Contains(s.Gateway) {
				return n.Interface, s.Gateway, nil
			}
		}
	}
	return "", netip.Addr{}, errors.New("expected an IPv4-only Podman bridge with a private DNS gateway")
}

func (p *Podman) Close(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	if p.keeper {
		if _, err := podman(ctx, "rm", "--force", "--ignore", p.name); err != nil {
			return err
		}
		p.keeper = false
	}
	// Never remove the rules while the network can still carry VM traffic.
	if p.created {
		if _, err := podman(ctx, "network", "rm", p.name); err != nil {
			return err
		}
		p.created = false
	}
	if p.hold == nil {
		return nil
	}
	// The hold keeps the namespace, and so the table, until it is released.
	_, err := nft(ctx, "destroy table bridge "+p.name+"\n")
	err = errors.Join(err, p.hold.release(ctx))
	p.hold = nil
	return err
}

// RemoveLeftovers removes the labeled containers, networks and rule tables
// of earlier runs, for the launcher to call before it creates any. Rules go
// only once their network is gone; anything without the label is left alone.
// It assumes one launcher per user: another's running VMs go too.
func RemoveLeftovers(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	filter := "label=" + labelKey
	containers, err := podman(ctx, "ps", "--all", "--quiet", "--filter", filter)
	if err != nil {
		return err
	}
	if ids := strings.Fields(string(containers)); len(ids) != 0 {
		if _, err := podman(ctx, append([]string{"rm", "--force", "--ignore", "--"}, ids...)...); err != nil {
			return err
		}
	}
	networks, err := podman(ctx, "network", "ls", "--quiet", "--filter", filter)
	if err != nil {
		return err
	}
	if names := strings.Fields(string(networks)); len(names) != 0 {
		if _, err := podman(ctx, append([]string{"network", "rm", "--"}, names...)...); err != nil {
			return err
		}
	}
	tables, err := labeledTables(ctx)
	if err != nil {
		return err
	}
	remaining, err := podman(ctx, "network", "ls", "--quiet")
	if err != nil {
		return err
	}
	var script strings.Builder
	for _, table := range tables {
		if tableName.MatchString(table) && !slices.Contains(strings.Fields(string(remaining)), table) {
			fmt.Fprintf(&script, "destroy table bridge %s\n", table)
		}
	}
	if script.Len() == 0 {
		return nil
	}
	if _, err := nft(ctx, script.String()); err != nil {
		return fmt.Errorf("removing leftover VM network rules: %w", err)
	}
	return nil
}

// nftWrapper runs nft with its output on a pipe made inside the namespace.
// Under SELinux nft runs in a domain of its own that may not use pipes made
// outside Podman: they become /dev/null, so nft would read no rules and print
// nothing. For the same reason rules go to nft as an argument, not on stdin.
// The namespace hold runs only sh and cat, which keep the caller's domain.
const nftWrapper = `if out=$(nft "$@" 2>&1); then printf '%s\n' "$out"; else rc=$?; printf '%s\n' "$out" >&2; exit $rc; fi`

// nftCommand runs nft in Podman's rootless network namespace, where the
// bridges are. Tests that run in a namespace of their own skip Podman.
var nftCommand = []string{"podman", "unshare", "--rootless-netns", "sh", "-c", nftWrapper, "nft"}

// maxArgLen is Linux's limit on one argument, its terminating NUL included.
const maxArgLen = 128 << 10

func podman(ctx context.Context, args ...string) ([]byte, error) {
	return command(ctx, "podman", args...)
}

func nft(ctx context.Context, args ...string) ([]byte, error) {
	for _, arg := range args {
		if len(arg) >= maxArgLen {
			return nil, fmt.Errorf("nft input of %d bytes is over the %d-byte limit for one argument", len(arg), maxArgLen-1)
		}
	}
	return command(ctx, nftCommand[0], append(slices.Clone(nftCommand[1:]), args...)...)
}

// command runs a program and, once ctx ends, kills and reaps it.
func command(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) != 0 {
			return nil, fmt.Errorf("%s %s: %w: %s", name, args[0], err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return out, nil
}
