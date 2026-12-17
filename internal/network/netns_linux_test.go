package network

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"testing"
	"time"
)

const (
	netnsChild = "RUNNER_BCVK_NETNS_CHILD"
	// CI sets this so that the test fails rather than skips.
	netnsRequired = "RUNNER_BCVK_REQUIRE_NETNS"
)

// TestRulesInNamespace loads the real rules with nft onto a bridge in an
// unprivileged user and network namespace, sends frames through it and
// checks which come out.
func TestRulesInNamespace(t *testing.T) {
	if os.Getenv(netnsChild) != "" {
		rulesInNamespace(t)
		return
	}
	skip := func(format string, args ...any) {
		if os.Getenv(netnsRequired) != "" {
			t.Fatalf(format, args...)
		}
		t.Skipf(format, args...)
	}
	for _, tool := range []string{"nft", "ip", "unshare"} {
		if _, err := exec.LookPath(tool); err != nil {
			skip("needs nft, ip and unshare (nftables, iproute2, util-linux): %v", err)
		}
	}
	unshare := []string{"unshare", "--user", "--map-root-user", "--net"}
	if out, err := exec.Command(unshare[0], append(unshare[1:], "true")...).CombinedOutput(); err != nil {
		skip("cannot create an unprivileged user and network namespace (%v: %s); "+
			"on Ubuntu, set kernel.apparmor_restrict_unprivileged_userns=0", err, bytes.TrimSpace(out))
	}
	cmd := exec.CommandContext(t.Context(), unshare[0],
		append(unshare[1:], os.Args[0], "-test.run=^TestRulesInNamespace$", "-test.v")...)
	cmd.Env = append(os.Environ(), netnsChild+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("in the namespace: %v\n%s", err, out)
	}
}

type frameProbe struct {
	name     string
	from, to string // interfaces
	frame    func(marker []byte) []byte
	pass     bool
}

var (
	testVM       = netip.MustParseAddr("10.0.0.2")
	testResolver = netip.MustParseAddr("10.0.0.1")
	testPublic   = netip.MustParseAddr("192.0.2.1")
	testExtra    = []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("198.51.100.7/32")}
)

func rulesInNamespace(t *testing.T) {
	// Two veth pairs, each with one end a port of the bridge. Frames from the
	// VM's side go through the bridge to the outside.
	const bridge, vm, out = "testbr", "testvm", "testout"
	for _, args := range [][]string{
		{"link", "add", "name", bridge, "type", "bridge"},
		{"link", "add", "name", vm, "type", "veth", "peer", "name", vm + "port"},
		{"link", "add", "name", out, "type", "veth", "peer", "name", out + "port"},
		{"link", "set", "dev", vm + "port", "master", bridge},
		{"link", "set", "dev", out + "port", "master", bridge},
	} {
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %q: %v: %s", args, err, out)
		}
	}
	for _, link := range []string{bridge, vm, vm + "port", out, out + "port"} {
		if out, err := exec.Command("ip", "link", "set", "dev", link, "up").CombinedOutput(); err != nil {
			t.Fatalf("ip link set %s up: %v: %s", link, err, out)
		}
	}
	saved := nftCommand
	nftCommand = []string{"sh", "-c", nftWrapper, "nft"}
	defer func() { nftCommand = saved }()
	prefixes, err := blocked(testExtra)
	if err != nil {
		t.Fatal(err)
	}
	p := &Podman{name: "runner_bcvk_test"}
	// Load twice: the second replaces the first.
	for range 2 {
		if err := p.loadAndCheck(t.Context(), rules(p.name, bridge, testResolver, prefixes)); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("nft", "add", "table", "bridge", "unlabeled").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if tables, err := labeledTables(t.Context()); err != nil || !slices.Equal(tables, []string{p.name}) {
		t.Fatalf("labeled tables = %q, %v", tables, err)
	}
	if err := p.checkPrivateDrops(t.Context()); err == nil {
		t.Fatal("the counter registered a drop before any probe")
	}

	sockets := map[string]int{}
	for _, link := range []string{vm, out, bridge} {
		sockets[link] = packetSocket(t, link)
	}
	// Wait until both veth pairs carry frames.
	ready := frameProbe{"ready", vm, out, func(m []byte) []byte { return ipv4(testPublic, udp, 9, m) }, true}
	for i := 0; !slices.Contains(exchange(t, sockets, []frameProbe{ready}, 100*time.Millisecond), 0); i++ {
		if i == 50 {
			t.Fatal("the test bridge does not forward frames")
		}
	}

	probes := []frameProbe{
		{"arp", vm, out, arp, true},
		{"ipv6 in", vm, out, ipv6, false},
		{"ipv6 out", bridge, vm, ipv6, false},
		{"ipv4 out", bridge, vm, func(m []byte) []byte { return ipv4(testResolver, udp, 9, m) }, true},
		{"dns udp", vm, out, func(m []byte) []byte { return ipv4(testResolver, udp, 53, m) }, true},
		{"dns tcp", vm, out, func(m []byte) []byte { return ipv4(testResolver, tcp, 53, m) }, true},
		{"resolver http", vm, out, func(m []byte) []byte { return ipv4(testResolver, tcp, 80, m) }, false},
		{"resolver ntp", vm, out, func(m []byte) []byte { return ipv4(testResolver, udp, 123, m) }, false},
		{"802.1Q public", vm, out, func(m []byte) []byte { return tagged(ipv4(testPublic, tcp, 443, m), 0x8100) }, false},
		{"802.1Q ipv6", vm, out, func(m []byte) []byte { return tagged(ipv6(m), 0x8100) }, false},
		{"802.1ad public", vm, out, func(m []byte) []byte { return tagged(tagged(ipv4(testPublic, tcp, 443, m), 0x8100), 0x88a8) }, false},
	}
	// Each range's ends and the addresses just outside, which may belong to
	// a neighbouring range, both to another port and to the host's stack.
	for _, prefix := range prefixes {
		first, last := prefix.Addr(), lastAddr(prefix)
		for _, addr := range []netip.Addr{first, last, first.Prev(), last.Next()} {
			if !addr.IsValid() {
				continue
			}
			for _, to := range []string{out, bridge} {
				probes = append(probes, frameProbe{"to " + addr.String(), vm, to,
					func(m []byte) []byte { return ipv4(addr, tcp, 443, m) }, !isBlocked(addr, prefixes)})
			}
		}
	}
	seen := exchange(t, sockets, probes, 500*time.Millisecond)
	for i, pr := range probes {
		if passed := slices.Contains(seen, i); passed != pr.pass {
			t.Errorf("%s from %s to %s: passed %t, want %t", pr.name, pr.from, pr.to, passed, pr.pass)
		}
	}
	if err := p.checkPrivateDrops(t.Context()); err != nil {
		t.Error(err)
	}
}

// exchange sends each probe with its index as a marker and returns the
// indexes of those that arrived where expected.
func exchange(t *testing.T, sockets map[string]int, probes []frameProbe, wait time.Duration) []int {
	t.Helper()
	nonce := time.Now().UnixNano()
	marker := func(i int) []byte { return fmt.Appendf(nil, "runner-bcvk-probe-%d-%d.", nonce, i) }
	for i, pr := range probes {
		if _, err := syscall.Write(sockets[pr.from], pr.frame(marker(i))); err != nil {
			t.Fatalf("sending %s on %s: %v", pr.name, pr.from, err)
		}
	}
	var seen []int
	buf := make([]byte, 65536)
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); {
		for link, fd := range sockets {
			n, from, err := syscall.Recvfrom(fd, buf, 0)
			if err == syscall.EAGAIN || err == syscall.EINTR {
				continue
			}
			if err != nil {
				t.Fatalf("receiving on %s: %v", link, err)
			}
			if from.(*syscall.SockaddrLinklayer).Pkttype == syscall.PACKET_OUTGOING {
				continue
			}
			for i, pr := range probes {
				if pr.to == link && bytes.Contains(buf[:n], marker(i)) && !slices.Contains(seen, i) {
					seen = append(seen, i)
				}
			}
		}
	}
	return seen
}

func packetSocket(t *testing.T, link string) int {
	t.Helper()
	ifi, err := net.InterfaceByName(link)
	if err != nil {
		t.Fatal(err)
	}
	all := htons(syscall.ETH_P_ALL)
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, int(all))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrLinklayer{Protocol: all, Ifindex: ifi.Index}); err != nil {
		t.Fatal(err)
	}
	timeout := syscall.Timeval{Usec: 10000}
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &timeout); err != nil {
		t.Fatal(err)
	}
	return fd
}

func htons(v uint16) uint16 {
	return binary.NativeEndian.Uint16(binary.BigEndian.AppendUint16(nil, v))
}

func lastAddr(p netip.Prefix) netip.Addr {
	a := p.Addr().As4()
	host := ^uint32(0) >> p.Bits()
	return netip.AddrFrom4([4]byte(binary.BigEndian.AppendUint32(nil, binary.BigEndian.Uint32(a[:])|host)))
}

const (
	tcp = 6
	udp = 17
)

// ethernet broadcasts, so the bridge floods every frame to all ports.
func ethernet(etherType uint16, payload []byte) []byte {
	frame := slices.Concat(bytes.Repeat([]byte{0xff}, 6), []byte{0x02, 0, 0, 0, 0, 0x02})
	return append(binary.BigEndian.AppendUint16(frame, etherType), payload...)
}

func ipv4(dst netip.Addr, proto byte, port uint16, marker []byte) []byte {
	l4 := binary.BigEndian.AppendUint16(nil, 40000)
	l4 = binary.BigEndian.AppendUint16(l4, port)
	if proto == tcp {
		// Sequence and acknowledgement numbers, a five-word header with
		// SYN set, the window, checksum and urgent pointer.
		l4 = append(l4, 0, 0, 0, 1, 0, 0, 0, 0, 0x50, 0x02, 0xff, 0xff, 0, 0, 0, 0)
	} else {
		l4 = binary.BigEndian.AppendUint16(l4, uint16(8+len(marker)))
		l4 = append(l4, 0, 0)
	}
	l4 = append(l4, marker...)
	header := []byte{0x45, 0, 0, 0, 0, 0, 0x40, 0, 64, proto, 0, 0}
	binary.BigEndian.PutUint16(header[2:], uint16(20+len(l4)))
	header = append(header, testVM.AsSlice()...)
	header = append(header, dst.AsSlice()...)
	var sum uint32
	for i := 0; i < len(header); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(header[i:]))
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	binary.BigEndian.PutUint16(header[10:], ^uint16(sum))
	return ethernet(0x0800, append(header, l4...))
}

func ipv6(marker []byte) []byte {
	l4 := []byte{0x9c, 0x40, 0, 9, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(l4[4:], uint16(8+len(marker)))
	l4 = append(l4, marker...)
	header := []byte{0x60, 0, 0, 0, 0, 0, udp, 64}
	binary.BigEndian.PutUint16(header[4:], uint16(len(l4)))
	header = append(header, netip.MustParseAddr("fe80::2").AsSlice()...)
	header = append(header, netip.MustParseAddr("ff02::1").AsSlice()...)
	return ethernet(0x86dd, append(header, l4...))
}

// tagged inserts a VLAN tag with ID 1 after the MAC addresses.
func tagged(frame []byte, tpid uint16) []byte {
	tag := binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(nil, tpid), 1)
	return slices.Concat(frame[:12], tag, frame[12:])
}

// arp is a request for the resolver, with the marker as trailing padding.
func arp(marker []byte) []byte {
	body := []byte{0, 1, 0x08, 0, 6, 4, 0, 1, 0x02, 0, 0, 0, 0, 0x02}
	body = append(body, testVM.AsSlice()...)
	body = append(body, 0, 0, 0, 0, 0, 0)
	body = append(body, testResolver.AsSlice()...)
	return ethernet(0x0806, append(body, marker...))
}
