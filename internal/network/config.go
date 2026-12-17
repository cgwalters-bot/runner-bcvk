package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type podmanInfo struct {
	Host struct {
		NetworkBackend     string
		RootlessNetworkCmd string
		Security           struct{ Rootless bool }
	}
	Store struct{ RunRoot string }
}

// checkPodman refuses a Podman whose network setup the rules don't cover.
func checkPodman(ctx context.Context) (podmanInfo, error) {
	var info podmanInfo
	out, err := podman(ctx, "info", "--format", "json")
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return info, fmt.Errorf("decoding podman info: %w", err)
	}
	cmd := info.Host.RootlessNetworkCmd
	if !info.Host.Security.Rootless || info.Host.NetworkBackend != "netavark" || (cmd != "pasta" && cmd != "slirp4netns") {
		return info, fmt.Errorf("expected rootless Podman with Netavark and pasta or slirp4netns, got backend %q and %q",
			info.Host.NetworkBackend, cmd)
	}
	if !filepath.IsAbs(info.Store.RunRoot) {
		return info, fmt.Errorf("expected an absolute Podman run root, got %q", info.Store.RunRoot)
	}
	return info, nil
}

func (info podmanInfo) netnsDir() string {
	return filepath.Join(info.Store.RunRoot, "networks", "rootless-netns")
}

type networkHelper struct {
	pid     int
	cmdline string
}

// Podman may restart a dead helper in an existing namespace, using today's
// options. Have Podman start one in an empty, temporary store to check those
// options too, without restarting another workload's network or parsing
// containers.conf ourselves. The launcher account must keep its Podman
// configuration unchanged while VMs run.
func (info podmanInfo) checkFreshHelper(ctx context.Context) (err error) {
	dir, err := os.MkdirTemp("", "runner-bcvk-network-")
	if err != nil {
		return fmt.Errorf("creating a temporary Podman store: %w", err)
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	info.Store.RunRoot = filepath.Join(dir, "run")
	// Enter the existing user namespace before changing stores. Its pause
	// process belongs to the real store, not the temporary one. Transient
	// storage keeps the state database in tmpdir even if static_dir is set.
	hold, err := holdNamespace(ctx, "unshare", "podman", "--root", filepath.Join(dir, "root"), "--runroot", info.Store.RunRoot,
		"--tmpdir", filepath.Join(dir, "tmp"), "--storage-driver=vfs", "--transient-store=true")
	if err != nil {
		return fmt.Errorf("starting a fresh Podman network helper: %w", err)
	}
	defer func() { err = errors.Join(err, hold.release(ctx)) }()
	if _, err := info.checkHelper(ctx); err != nil {
		return fmt.Errorf("checking fresh Podman network helper: %w", err)
	}
	if hold.exited() {
		return fmt.Errorf("the fresh Podman network namespace reference exited")
	}
	return nil
}

// The namespace can predate this invocation and use different settings from
// today's containers.conf. Check the process identified by Podman's rootless
// netns state after starting the keeper, not the configuration files.
func (info podmanInfo) checkHelper(ctx context.Context) (networkHelper, error) {
	var helper networkHelper
	dir := info.netnsDir()
	pidFile := filepath.Join(dir, "rootless-netns-conn.pid")
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return helper, fmt.Errorf("reading Podman's network helper PID: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return helper, fmt.Errorf("invalid Podman network helper PID in %s", pidFile)
	}
	// Use Podman's user namespace, without entering (and potentially
	// recreating the helper for) the network namespace being checked.
	out, err := podman(ctx, "unshare", "cat", fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return helper, fmt.Errorf("reading Podman's network helper arguments: %w", err)
	}
	argv, ok := strings.CutSuffix(string(out), "\x00")
	args := strings.Split(argv, "\x00")
	cmd := info.Host.RootlessNetworkCmd
	if !ok || filepath.Base(args[0]) != cmd {
		return helper, fmt.Errorf("expected a running %s helper for Podman's rootless network", cmd)
	}
	if err := checkHelperArgs(cmd, args[1:], filepath.Join(dir, "rootless-netns"), pidFile); err != nil {
		return helper, err
	}
	return networkHelper{pid: pid, cmdline: string(out)}, nil
}

// Accept the helper options Podman 5 uses for its shared rootless bridge
// namespace, with only known-safe variations. In particular the firewall runs
// before address translation, so require gateway/loopback mapping to be off
// and reject custom forwards. Unknown command lines fail closed.
func checkHelperArgs(cmd string, args []string, nsPath string, pidFile string) error {
	var required, optional map[string]string
	if cmd == "pasta" {
		required = map[string]string{
			"--config-net": "", "--pid": pidFile, "--netns": nsPath,
			"--dns-forward": "169.254.1.1", "--no-map-gw": "",
			"-t": "none", "-u": "none", "-T": "none", "-U": "none",
		}
		optional = map[string]string{"--quiet": "", "--ipv4-only": "", "-4": "", "--map-guest-addr": "169.254.1.2"}
	} else {
		target := []string{"--netns-type=path", nsPath, "tap0"}
		if len(args) < len(target) || !slices.Equal(args[len(args)-len(target):], target) {
			return fmt.Errorf("slirp4netns does not target Podman's rootless network namespace")
		}
		args = args[:len(args)-len(target)]
		required = map[string]string{"--disable-host-loopback": "", "-c": "", "-r": "3"}
		optional = map[string]string{"--mtu=65520": "", "--enable-sandbox": "", "--enable-seccomp": "", "--enable-ipv6": ""}
	}
	seen := make(map[string]bool)
	for len(args) > 0 {
		opt := args[0]
		args = args[1:]
		value, known := required[opt]
		if !known {
			value, known = optional[opt]
		}
		if !known || (seen[opt] && opt != "--no-map-gw") {
			return fmt.Errorf("unrecognized %s argument %q or duplicate option", cmd, opt)
		}
		seen[opt] = true
		if value != "" {
			if len(args) == 0 || args[0] != value {
				return fmt.Errorf("unexpected %s value for %s", cmd, opt)
			}
			args = args[1:]
		}
	}
	for opt := range required {
		if !seen[opt] {
			return fmt.Errorf("required %s option %s is missing", cmd, opt)
		}
	}
	return nil
}

// hostAddresses lists this host's IPv4 addresses that prefixes don't cover:
// pasta and slirp4netns turn a connection to one into one from the host to
// itself. Ready reads them again before each boot.
func hostAddresses(prefixes []netip.Prefix) ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("listing the host's addresses: %w", err)
	}
	var host []netip.Prefix
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if addr, ok := netip.AddrFromSlice(ipnet.IP); ok {
			if addr = addr.Unmap(); addr.Is4() && !isBlocked(addr, prefixes) {
				host = append(host, netip.PrefixFrom(addr, 32))
			}
		}
	}
	return host, nil
}

// pastaAddresses refuses the addresses Podman had pasta map to the host
// unless the rules block them, and returns the host's addresses that pasta
// copied into the namespace: traffic to those stays in the namespace, where
// other containers' published ports are. It needs the namespace up.
func pastaAddresses(info podmanInfo, prefixes []netip.Prefix) ([]netip.Prefix, error) {
	if info.Host.RootlessNetworkCmd != "pasta" {
		return nil, nil
	}
	path := filepath.Join(info.netnsDir(), "info.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading Podman's pasta settings: %w", err)
	}
	var netns struct{ IPAddresses, DnsForwardIps, MapGuestIps []netip.Addr }
	if err := json.Unmarshal(data, &netns); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", path, err)
	}
	// The rules drop all IPv6.
	for _, addr := range append(netns.DnsForwardIps, netns.MapGuestIps...) {
		if addr.Unmap().Is4() && !isBlocked(addr, prefixes) {
			return nil, fmt.Errorf("pasta maps %s to the host, outside the blocked destinations", addr)
		}
	}
	var host []netip.Prefix
	for _, addr := range netns.IPAddresses {
		if addr = addr.Unmap(); addr.Is4() && !isBlocked(addr, prefixes) {
			host = append(host, netip.PrefixFrom(addr, 32))
		}
	}
	return host, nil
}
