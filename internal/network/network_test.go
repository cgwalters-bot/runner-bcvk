package network

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSelfTest(t *testing.T) {
	const held = "info create inspect keeper start hold"
	const checked = held + " helper"
	const probed = checked + " probe-hold probe-helper probe-release"
	const listed = probed + " load list"
	const start = listed + " status helper"
	const cleanup = " rm network-rm destroy release"
	const boot = " bcvk counter rm"
	for _, tc := range []struct {
		mode, log, problem string
	}{
		{"", start + boot + cleanup, ""},
		{"zero-counter", start + boot + cleanup, ""},
		{"slirp4netns", start + boot + cleanup, ""},
		{"docker", "info", "expected rootless Podman"},
		{"ipv6", "info create inspect network-rm", "expected an IPv4-only"},
		{"hold-error", held + " rm network-rm", "did not enter"},
		{"pasta-public", probed + cleanup, "pasta maps 192.0.2.1"},
		{"pasta-loopback", checked + cleanup, "unrecognized pasta argument"},
		{"pasta-gateway", checked + cleanup, "required pasta option --no-map-gw is missing"},
		{"pasta-port", checked + cleanup, "unexpected pasta value for -T"},
		{"slirp-loopback", checked + cleanup, "required slirp4netns option --disable-host-loopback is missing"},
		{"helper-unreadable", checked + cleanup, "reading Podman's network helper arguments"},
		{"helper-mismatch", checked + cleanup, "expected a running pasta helper"},
		{"fresh-pasta-loopback", probed + cleanup, "checking fresh Podman network helper: unrecognized pasta argument"},
		{"helper-changed", start + cleanup, "network helper changed"},
		{"load-error", probed + " load" + cleanup, "loading VM network rules"},
		{"list-error", listed + cleanup, "reading VM network rules"},
		{"different", listed + cleanup, "differ from"},
		{"keeper-exited", listed + " status" + cleanup, "keeper is not running"},
		{"bcvk-error", start + " bcvk rm" + cleanup, "running VM network probes"},
		{"no-drops", start + boot + cleanup, "did not register"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir, log := fakeCommands(t, tc.mode)
			var out bytes.Buffer
			err := SelfTest(t.Context(), &out, "keeper-fixture", "vm-fixture", nil)
			if tc.problem == "" {
				if err != nil || !strings.Contains(out.String(), "IPv6 is disabled") ||
					!strings.Contains(out.String(), "Private address blocked; github.com reachable") {
					t.Fatalf("output = %q, error = %v", &out, err)
				}
				// pasta copied the host's address into the namespace.
				rules, err := os.ReadFile(filepath.Join(dir, "rules"))
				if err != nil || tc.mode != "slirp4netns" && !strings.Contains(string(rules), "ip daddr 192.0.2.10 drop") {
					t.Fatalf("the host's address is not blocked: %v\n%s", err, rules)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.problem) {
				t.Fatalf("got %v, want %q error", err, tc.problem)
			}
			assertLog(t, log, tc.log)
		})
	}
}

func TestReadyRejectsIPv6Extra(t *testing.T) {
	_, log := fakeCommands(t, "")
	p := New("keeper-fixture", []netip.Prefix{netip.MustParsePrefix("fd00::/8")})
	if err := p.Ready(t.Context()); err == nil || !strings.Contains(err.Error(), "not an IPv4 prefix") {
		t.Fatalf("got %v, want an IPv4 prefix error", err)
	}
	if _, err := os.Stat(log); err == nil {
		t.Fatal("Ready ran commands before refusing the configuration")
	}
}

func TestReadyRejectsLongRules(t *testing.T) {
	_, log := fakeCommands(t, "")
	var extra []netip.Prefix
	for i := range 1 << 12 {
		extra = append(extra, netip.PrefixFrom(netip.AddrFrom4([4]byte{203, 0, byte(i >> 8), byte(i)}), 32))
	}
	p := New("keeper-fixture", extra)
	defer p.Close(t.Context())
	if err := p.Ready(t.Context()); err == nil || !strings.Contains(err.Error(), "limit for one argument") {
		t.Fatalf("got %v, want an argument limit error", err)
	}
	if data, _ := os.ReadFile(log); strings.Contains(string(data), "load") {
		t.Fatal("Ready ran nft with the rules")
	}
}

func TestRemoveLeftovers(t *testing.T) {
	_, log := fakeCommands(t, "")
	if err := RemoveLeftovers(t.Context()); err != nil {
		t.Fatal(err)
	}
	// runner_bcvk_live still has its network and other_table has no label.
	assertLog(t, log, "ps rm:runner_bcvk_old-vm network-ls network-rm:runner_bcvk_old tables network-ls destroy:runner_bcvk_old")
}

func TestHoldStallIsReaped(t *testing.T) {
	dir, _ := fakeCommands(t, "hold-stall")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := holdNamespace(ctx)
		result <- err
	}()
	var data []byte
	err := fmt.Errorf("the fake hold did not start")
	for range 100 {
		if data, err = os.ReadFile(filepath.Join(dir, "hold.pid")); err == nil && len(data) != 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	var pid int
	if err == nil {
		_, err = fmt.Sscan(string(data), &pid)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := <-result; err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("got %v, want a cancellation error", err)
	}
	// A zombie still accepts signal 0; only a reaped process is gone.
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Fatalf("stalled hold %d not reaped: %v", pid, err)
	}
}

func TestHoldOutlivesSetup(t *testing.T) {
	fakeCommands(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	h, err := holdNamespace(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	time.Sleep(200 * time.Millisecond)
	if h.exited() {
		t.Fatal("the hold ended with its setup context")
	}
	if err := h.release(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// fakeCommands puts fake podman, nft and bcvk first on PATH and returns
// their scratch directory and call log.
func fakeCommands(t *testing.T, mode string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_MODE", mode)
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_DIR", dir)
	t.Setenv("FAKE_BINARY", binary)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	for _, name := range []string{"podman", "nft", "bcvk"} {
		script := "#!/bin/sh\nexec \"$FAKE_BINARY\" -test.run='^TestFakeCommand$' -- " + name + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	mapped := "169.254.1.2"
	if mode == "pasta-public" {
		mapped = "192.0.2.1"
	}
	netns := filepath.Join(dir, "run", "networks", "rootless-netns")
	if err := os.MkdirAll(netns, 0700); err != nil {
		t.Fatal(err)
	}
	info := fmt.Sprintf(`{"IPAddresses":["192.0.2.10","2001:db8::1"],"DnsForwardIps":["169.254.1.1"],"MapGuestIps":[%q,"fd00::2"]}`, mapped)
	if err := os.WriteFile(filepath.Join(netns, "info.json"), []byte(info), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(netns, "rootless-netns-conn.pid"), []byte("123\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return dir, log
}

func assertLog(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(strings.Fields(string(data)), " "); got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestFakeCommand(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || os.Getenv("FAKE_LOG") == "" {
		return
	}
	name, args := os.Args[i+1], os.Args[i+2:]
	mode := os.Getenv("FAKE_MODE")
	log := func(event string) {
		f, err := os.OpenFile(os.Getenv("FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(f, event)
		f.Close()
	}
	switch name {
	case "podman":
		fakePodman(t, mode, args, log)
	case "nft":
		fakeNft(t, mode, args, log)
	case "bcvk":
		log("bcvk")
		if len(args) != 15 || !slices.Equal(args[:3], []string{"ephemeral", "run-ssh", "--name"}) ||
			args[4] != "--network" || args[3] != args[5]+"-vm" ||
			!slices.Equal(args[6:9], []string{"--label", "runner-bcvk=self-test", "vm-fixture"}) ||
			!slices.Equal(args[9:12], []string{"--", "sh", "-c"}) ||
			!strings.Contains(args[12], "https://github.com/") || args[14] != "http://10.0.0.1/" {
			t.Fatalf("unexpected bcvk invocation: %q", args)
		}
		if mode == "bcvk-error" {
			os.Exit(1)
		}
	default:
		t.Fatalf("unexpected fake command: %s", name)
	}
	os.Exit(0)
}

func fakePodman(t *testing.T, mode string, args []string, log func(string)) {
	fixture := filepath.Join(os.Getenv("FAKE_DIR"), "run", "networks", "rootless-netns")
	const hold = "printf 'R'; exec cat >/dev/null"
	if len(args) >= 2 && slices.Equal(args[:2], []string{"unshare", "podman"}) {
		if len(args) != 15 {
			t.Fatal(args)
		}
		dir := filepath.Dir(args[3])
		runroot := filepath.Join(dir, "run")
		if !slices.Equal(args, []string{"unshare", "podman", "--root", filepath.Join(dir, "root"), "--runroot", runroot,
			"--tmpdir", filepath.Join(dir, "tmp"), "--storage-driver=vfs", "--transient-store=true",
			"unshare", "--rootless-netns", "sh", "-c", hold}) {
			t.Fatal(args)
		}
		probe := filepath.Join(runroot, "networks", "rootless-netns")
		if err := os.MkdirAll(probe, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(probe, "rootless-netns-conn.pid"), []byte("124\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fixture, "probe-dir"), []byte(probe), 0600); err != nil {
			t.Fatal(err)
		}
		log("probe-hold")
		fakeHold(t)
		log("probe-release")
		return
	}
	switch args[0] {
	case "info":
		log("info")
		backend, cmd := "netavark", "pasta"
		if mode == "docker" {
			backend = "cni"
		} else if mode == "slirp4netns" || mode == "slirp-loopback" {
			cmd = "slirp4netns"
		}
		fmt.Printf(`{"host":{"networkBackend":%q,"rootlessNetworkCmd":%q,"security":{"rootless":true}},"store":{"runRoot":%q}}`,
			backend, cmd, filepath.Join(os.Getenv("FAKE_DIR"), "run"))
	case "network":
		switch args[1] {
		case "create":
			if !slices.Equal(args[2:len(args)-1], []string{"--driver=bridge", "--ipv6=false", "--label", "runner-bcvk=network"}) {
				t.Fatal(args)
			}
			log("create")
		case "inspect":
			log("inspect")
			fmt.Printf(`[{"name":%q,"driver":"bridge","network_interface":"testbridge","ipv6_enabled":%t,"dns_enabled":true,"subnets":[{"subnet":"10.0.0.0/24","gateway":"10.0.0.1"}]}]`, args[2], mode == "ipv6")
		case "ls":
			log("network-ls")
			switch {
			case slices.Equal(args[2:], []string{"--quiet", "--filter", "label=runner-bcvk"}):
				fmt.Println("runner_bcvk_old")
			case slices.Equal(args[2:], []string{"--quiet"}):
				fmt.Println("podman\nrunner_bcvk_live")
			default:
				t.Fatal(args)
			}
		case "rm":
			if args[2] == "--" {
				log("network-rm:" + strings.Join(args[3:], ","))
			} else if len(args) == 3 {
				log("network-rm")
			} else {
				t.Fatal(args)
			}
		default:
			t.Fatal(args)
		}
	case "create":
		want := []string{"create", "--pull=never", "--name", args[3], "--network", args[3], "--label", "runner-bcvk=keeper",
			"--entrypoint=sleep", "--", "keeper-fixture", "2147483647"}
		if !slices.Equal(args, want) {
			t.Fatal(args)
		}
		log("keeper")
	case "ps":
		if !slices.Equal(args, []string{"ps", "--all", "--quiet", "--filter", "label=runner-bcvk"}) {
			t.Fatal(args)
		}
		log("ps")
		fmt.Println("runner_bcvk_old-vm")
	case "start":
		log(args[0])
	case "rm":
		if args[3] == "--" {
			log("rm:" + strings.Join(args[4:], ","))
		} else {
			log("rm")
		}
	case "container":
		if len(args) != 5 || !slices.Equal(args[:4], []string{"container", "inspect", "--format", "{{.State.Running}}"}) {
			t.Fatal(args)
		}
		log("status")
		fmt.Println(mode != "keeper-exited")
	case "unshare":
		if slices.Equal(args, []string{"unshare", "cat", "/proc/123/cmdline"}) {
			log("helper")
			fakeHelperArgs(t, fixture, mode)
			return
		}
		if slices.Equal(args, []string{"unshare", "cat", "/proc/124/cmdline"}) {
			log("probe-helper")
			probe, err := os.ReadFile(filepath.Join(fixture, "probe-dir"))
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "slirp4netns":
			case "fresh-pasta-loopback":
				mode = "pasta-loopback"
			default:
				mode = ""
			}
			fakeHelperArgs(t, string(probe), mode)
			return
		}
		if slices.Equal(args, []string{"unshare", "--rootless-netns", "sh", "-c", hold}) {
			log("hold")
			pid := filepath.Join(os.Getenv("FAKE_DIR"), "hold.pid")
			if err := os.WriteFile(pid, []byte(fmt.Sprint(os.Getpid())), 0600); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "hold-error":
				os.Exit(1)
			case "hold-stall":
				time.Sleep(time.Hour)
			}
			fakeHold(t)
			log("release")
			return
		}
		// Run the wrapper, which finds the fake nft on PATH.
		if len(args) < 6 || !slices.Equal(args[:4], []string{"unshare", "--rootless-netns", "sh", "-c"}) || args[5] != "nft" {
			t.Fatal(args)
		}
		cmd := exec.Command(args[2], args[3:]...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatal(err)
			}
			os.Exit(exit.ExitCode())
		}
	default:
		t.Fatal(args)
	}
}

func fakeHold(t *testing.T) {
	fmt.Print("R")
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
}

func fakeHelperArgs(t *testing.T, dir, mode string) {
	ns := filepath.Join(dir, "rootless-netns")
	args := []string{"/usr/bin/pasta", "--config-net", "--pid", filepath.Join(dir, "rootless-netns-conn.pid"),
		"--dns-forward", "169.254.1.1", "-t", "none", "-u", "none", "-T", "none", "-U", "none",
		"--no-map-gw", "--quiet", "--netns", ns, "--map-guest-addr", "169.254.1.2"}
	switch mode {
	case "helper-unreadable":
		os.Exit(1)
	case "slirp4netns", "slirp-loopback", "helper-mismatch":
		args = []string{"/usr/bin/slirp4netns", "--disable-host-loopback", "--mtu=65520", "--enable-sandbox", "--enable-seccomp",
			"--enable-ipv6", "-c", "-r", "3", "--netns-type=path", ns, "tap0"}
		if mode == "slirp-loopback" {
			args = slices.Delete(args, 1, 2)
		}
	case "pasta-loopback":
		// Podman's info.json doesn't record this setting. Only the command
		// line of the already running helper shows it.
		args = slices.Insert(args, 2, "--map-host-loopback", "192.0.2.20")
	case "pasta-gateway":
		args = slices.DeleteFunc(args, func(arg string) bool { return arg == "--no-map-gw" })
	case "pasta-port":
		args[slices.Index(args, "-T")+1] = "8080"
	case "helper-changed":
		calls, err := os.ReadFile(os.Getenv("FAKE_LOG"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(calls), "status\n") {
			args = slices.Insert(args, 2, "--ipv4-only")
		}
	}
	fmt.Print(strings.Join(args, "\x00") + "\x00")
}

var generatedName = regexp.MustCompile(`^runner_bcvk_[0-9a-f]{16}$`)

// fakeNft keeps the last rules loaded and lists them back.
func fakeNft(t *testing.T, mode string, args []string, log func(string)) {
	saved := filepath.Join(os.Getenv("FAKE_DIR"), "rules")
	switch {
	case len(args) == 1 && strings.HasPrefix(args[0], "destroy table bridge "):
		data := args[0]
		first, rest, _ := strings.Cut(data, "\n")
		table, ok := strings.CutPrefix(first, "destroy table bridge ")
		if !ok {
			t.Fatalf("unexpected nft input %q", data)
		}
		if !strings.HasPrefix(rest, "table bridge "+table+" {") {
			for _, line := range strings.Split(strings.TrimSuffix(data, "\n"), "\n") {
				table, ok := strings.CutPrefix(line, "destroy table bridge ")
				if !ok {
					t.Fatalf("unexpected nft input %q", data)
				}
				// Only leftovers have names that are not random.
				if generatedName.MatchString(table) {
					log("destroy")
				} else {
					log("destroy:" + table)
				}
			}
			return
		}
		log("load")
		if mode == "load-error" {
			os.Exit(1)
		}
		if err := os.WriteFile(saved, []byte(rest), 0600); err != nil {
			t.Fatal(err)
		}
	case len(args) == 6 && slices.Equal(args[:5], []string{"-y", "-s", "list", "table", "bridge"}):
		log("list")
		if mode == "list-error" {
			os.Exit(1)
		}
		data, err := os.ReadFile(saved)
		if err != nil {
			t.Fatal(err)
		}
		out := string(data)
		if mode == "different" {
			out = strings.Replace(out, "udp dport 53 accept", "udp dport 54 accept", 1)
		}
		if mode != "zero-counter" {
			out = strings.Replace(out, "packets 0 bytes 0", "", 1)
		}
		fmt.Print(out)
	case slices.Equal(args, []string{"-j", "list", "tables", "bridge"}):
		log("tables")
		fmt.Print(`{"nftables":[{"metainfo":{}},` +
			`{"table":{"family":"bridge","name":"runner_bcvk_old","comment":"runner-bcvk"}},` +
			`{"table":{"family":"bridge","name":"runner_bcvk_live","comment":"runner-bcvk"}},` +
			`{"table":{"family":"bridge","name":"other_table"}}]}`)
	case len(args) == 6 && slices.Equal(args[:4], []string{"-j", "list", "counter", "bridge"}):
		log("counter")
		packets := 1
		if mode == "no-drops" {
			packets = 0
		}
		fmt.Printf(`{"nftables":[{"counter":{"family":"bridge","table":%q,"name":%q,"packets":%d}}]}`, args[4], args[5], packets)
	default:
		t.Fatal(args)
	}
}
