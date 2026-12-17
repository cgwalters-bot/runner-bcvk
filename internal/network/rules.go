package network

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

var blockedIPv4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// blocked returns the built-in ranges followed by the configured ones.
func blocked(extra []netip.Prefix) ([]netip.Prefix, error) {
	all := slices.Clone(blockedIPv4)
	for _, prefix := range extra {
		if !prefix.IsValid() || !prefix.Addr().Is4() {
			return nil, fmt.Errorf("extra blocked destination %v is not an IPv4 prefix; IPv6 is blocked entirely", prefix)
		}
		all = append(all, prefix.Masked())
	}
	return all, nil
}

func isBlocked(addr netip.Addr, prefixes []netip.Prefix) bool {
	return slices.ContainsFunc(prefixes, func(p netip.Prefix) bool { return p.Contains(addr.Unmap()) })
}

func rules(table, bridge string, resolver netip.Addr, prefixes []netip.Prefix) string {
	var b strings.Builder
	fmt.Fprintf(&b, "table bridge %s {\ncomment %q\n", table, labelKey)
	b.WriteString("counter private_v4 {\npackets 0 bytes 0\n}\n")
	// Filter before the routing decision, so neither locally delivered nor
	// switched traffic between containers can skip the destination checks.
	// Only untagged IPv4 and ARP get further: a VLAN tag or another
	// protocol, IPv6 included, could carry traffic past the address checks.
	b.WriteString("chain ingress {\ntype filter hook prerouting priority -300; policy accept;\n")
	fmt.Fprintf(&b, "meta ibrname %q ether type != { ip, arp } drop\n", bridge)
	for _, proto := range []string{"udp", "tcp"} {
		fmt.Fprintf(&b, "meta ibrname %q ip daddr %s %s dport 53 accept\n", bridge, resolver, proto)
	}
	// Count only the self-test's target: a refusal alone could mean that no
	// service was listening, and unrelated private traffic is not evidence.
	fmt.Fprintf(&b, "meta ibrname %q ip daddr %s tcp dport 80 counter name \"private_v4\" drop\n", bridge, resolver)
	for _, prefix := range prefixes {
		// nft lists a single address without its length.
		dest := prefix.String()
		if prefix.IsSingleIP() {
			dest = prefix.Addr().String()
		}
		fmt.Fprintf(&b, "meta ibrname %q ip daddr %s drop\n", bridge, dest)
	}
	// Podman does not assign IPv6 addresses. Drop IPv6 frames towards VMs
	// as well, including link-local traffic and router adverts.
	b.WriteString("}\nchain egress {\ntype filter hook postrouting priority -300; policy accept;\n")
	fmt.Fprintf(&b, "meta obrname %q ether type != { ip, arp } drop\n}\n}\n", bridge)
	return b.String()
}

func (p *Podman) loadAndCheck(ctx context.Context, want string) error {
	// Replace atomically, with no gap in filtering for VMs already running.
	if _, err := nft(ctx, "destroy table bridge "+p.name+"\n"+want); err != nil {
		return fmt.Errorf("loading VM network rules: %w", err)
	}
	// Only whitespace and the counter's runtime values are immaterial.
	got, err := nft(ctx, "-y", "-s", "list", "table", "bridge", p.name)
	if err != nil {
		return fmt.Errorf("reading VM network rules: %w", err)
	}
	if !slices.Equal(statelessFields(string(got)), statelessFields(want)) {
		return errors.New("installed VM network rules differ from the expected rules")
	}
	return nil
}

func statelessFields(rules string) []string {
	// nft versions either print zero values or omit the initial values in a
	// stateless named counter. Compare both forms as an empty declaration.
	flat := strings.Join(strings.Fields(rules), " ")
	flat = strings.Replace(flat, "counter private_v4 { packets 0 bytes 0 }", "counter private_v4 { }", 1)
	return strings.Fields(flat)
}

// labeledTables lists the bridge tables whose comment is the label.
func labeledTables(ctx context.Context) ([]string, error) {
	out, err := nft(ctx, "-j", "list", "tables", "bridge")
	if err != nil {
		return nil, fmt.Errorf("listing VM network rules: %w", err)
	}
	var result struct {
		Nftables []struct {
			Table *struct{ Family, Name, Comment string }
		}
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("decoding VM network rules: %w", err)
	}
	var names []string
	for _, entry := range result.Nftables {
		if t := entry.Table; t != nil && t.Family == "bridge" && t.Comment == labelKey {
			names = append(names, t.Name)
		}
	}
	return names, nil
}
