package wireguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	wgconn "golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
)

// Each tunnel gets its own interface name and routing table: Reload (and
// Test Connection) start the new tunnel while the old one still runs, and a
// fixed name made that fail with EBUSY, so an active WireGuard config could
// never be changed or re-tested.
var tunnelSeq atomic.Uint32

const (
	linkPrefix = "drakkarwg"
	// tableBase: AllowedIPs routes live in a per-tunnel routing table that
	// only sockets bound to the tunnel interface consult (ip rule "oif
	// <link> lookup <table>"). They used to go into the main table, where
	// any prefix narrower than /0 (0.0.0.0/1 + 128.0.0.0/1, a LAN /24, ::/0
	// as the only IPv6 default) captured ordinary container traffic --
	// including WireGuard's own UDP packets to the endpoint.
	tableBase = 51820
	rulePrio  = 10000
)

// Tunnel is a live WireGuard device bound to a real kernel TUN interface --
// wireguard-go still performs the encryption/handshake entirely in
// userspace (no kernel WireGuard module required), but the decrypted
// plaintext IP/TCP traffic is handed to the real Linux kernel network
// stack via the TUN device, not a userspace-reimplemented one.
//
// This replaced an earlier implementation built on
// golang.zx2c4.com/wireguard/tun/netstack (a gVisor-based userspace
// network stack, chosen because the container originally had no
// /dev/net/tun/NET_ADMIN access). That was confirmed live (2026-07-27) to
// corrupt NNTP article data under real concurrent connection load --
// yEnc CRC mismatches and "article missing" errors occurred constantly at
// 25 and even 2 concurrent connections through the tunnel, and vanished
// entirely only when serialized to exactly 1 -- almost certainly a
// demultiplexing bug in gVisor's from-scratch TCP/IP stack under
// concurrency, not a WireGuard protocol limitation (a normal kernel
// WireGuard interface handles many concurrent connections over one tunnel
// without issue, which is exactly what this real-TUN approach restores).
type Tunnel struct {
	dev         *device.Device
	tunDev      tun.Device
	linkName    string
	table       int
	dialTimeout time.Duration
	// dns resolves hostnames through the tunnel (the config's DNS=
	// servers) so lookups for Usenet/indexer hosts don't leave via the
	// container's normal resolver; nil uses the system resolver.
	dns *net.Resolver
}

// Start brings up a real kernel TUN interface, configures it (address,
// MTU, a metric-999999 route per AllowedIPs -- see wgRouteMetric), and
// layers a userspace WireGuard device on top of it. On any failure no
// partial device or interface is left running -- the caller can safely
// retry or fall back to the previously active route.
//
// Requires NET_ADMIN and /dev/net/tun (granted to the Drakkar container
// specifically for this). Returns a clear, actionable error if either is
// unavailable rather than silently falling back to an unprotected route.
func Start(cfg *Config) (*Tunnel, error) {
	return StartWithTimeout(cfg, 15*time.Second)
}

// StartWithTimeout is Start with the dial timeout used for connections
// through the tunnel (the WireGuard "connection timeout" setting).
func StartWithTimeout(cfg *Config, dialTimeout time.Duration) (*Tunnel, error) {
	seq := tunnelSeq.Add(1) % 1000
	linkName := fmt.Sprintf("%s%d", linkPrefix, seq)
	table := tableBase + int(seq)
	resolved, err := resolveEndpoints(cfg)
	if err != nil {
		return nil, err
	}
	cfg = resolved
	tunDev, err := tun.CreateTUN(linkName, cfg.MTU)
	if err != nil {
		return nil, fmt.Errorf("wireguard: create tun device (needs NET_ADMIN + /dev/net/tun): %w", err)
	}
	realName, err := tunDev.Name()
	if err != nil {
		tunDev.Close()
		return nil, fmt.Errorf("wireguard: get tun interface name: %w", err)
	}

	logger := device.NewLogger(device.LogLevelError, "wireguard: ")
	dev := device.NewDevice(tunDev, wgconn.NewDefaultBind(), logger)

	if err := dev.IpcSet(uapiConfig(cfg)); err != nil {
		dev.Close()
		return nil, fmt.Errorf("wireguard: configure device: %w", err)
	}
	if err := configureLink(realName, cfg, table); err != nil {
		dev.Close()
		removeRouting(realName, table)
		return nil, fmt.Errorf("wireguard: configure interface: %w", err)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		removeRouting(realName, table)
		return nil, fmt.Errorf("wireguard: bring device up: %w", err)
	}

	t := &Tunnel{dev: dev, tunDev: tunDev, linkName: realName, table: table, dialTimeout: dialTimeout}
	t.dns = tunnelResolver(t, cfg.DNS)
	return t, nil
}

// resolveEndpoints returns a copy of cfg whose peer endpoints are IP:port.
// The device only accepts literal addresses, so a hostname endpoint (what
// most providers' configs use) failed to configure. IPv4 is preferred.
func resolveEndpoints(cfg *Config) (*Config, error) {
	out := *cfg
	out.Peers = append([]Peer(nil), cfg.Peers...)
	for i, p := range out.Peers {
		host, port, err := net.SplitHostPort(p.Endpoint)
		if err != nil || host == "" {
			continue
		}
		if _, err := netip.ParseAddr(host); err == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		cancel()
		if err != nil || len(addrs) == 0 {
			return nil, fmt.Errorf("wireguard: resolve endpoint %s: %v", host, err)
		}
		pick := addrs[0]
		for _, a := range addrs {
			if a.Unmap().Is4() {
				pick = a.Unmap()
				break
			}
		}
		out.Peers[i].Endpoint = net.JoinHostPort(pick.String(), port)
	}
	return &out, nil
}

// configureLink assigns cfg.Address, sets the MTU, brings the link up, and
// adds a wgRouteMetric-priority route for every peer's AllowedIPs -- all
// via netlink directly (no shelling out to ip/wg-quick, which aren't
// guaranteed present in a minimal container image).
func configureLink(name string, cfg *Config, table int) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return fmt.Errorf("find link %s: %w", name, err)
	}
	skippedV6 := false
	for _, addr := range cfg.Address {
		nlAddr := &netlink.Addr{IPNet: prefixToIPNet(addr)}
		if err := netlink.AddrAdd(link, nlAddr); err != nil {
			// Docker networks without IPv6 refuse IPv6 addresses; a typical
			// dual-stack provider config must still work over IPv4.
			if addr.Addr().Is6() {
				skippedV6 = true
				continue
			}
			return fmt.Errorf("add address %s: %w", addr, err)
		}
	}
	if err := netlink.LinkSetMTU(link, cfg.MTU); err != nil {
		return fmt.Errorf("set mtu %d: %w", cfg.MTU, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("link up: %w", err)
	}
	for _, peer := range cfg.Peers {
		for _, allowed := range peer.AllowedIPs {
			if skippedV6 && allowed.Addr().Is6() {
				continue
			}
			route := &netlink.Route{
				LinkIndex: link.Attrs().Index,
				Dst:       prefixToIPNet(allowed),
				Table:     table,
			}
			if err := netlink.RouteAdd(route); err != nil && !errors.Is(err, unix.EEXIST) {
				return fmt.Errorf("add route for %s: %w", allowed, err)
			}
		}
	}
	// Only sockets bound to this interface use the table.
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		if family == unix.AF_INET6 && skippedV6 {
			continue
		}
		rule := netlink.NewRule()
		rule.Family = family
		rule.OifName = name
		rule.Table = table
		rule.Priority = rulePrio
		if err := netlink.RuleAdd(rule); err != nil && !errors.Is(err, unix.EEXIST) {
			if family == unix.AF_INET6 {
				continue // no IPv6 policy routing available
			}
			return fmt.Errorf("add routing rule: %w", err)
		}
	}
	return nil
}

// removeRouting deletes the routing rules for name/table and the interface
// (its routes go with it). Best effort.
func removeRouting(name string, table int) {
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		rule := netlink.NewRule()
		rule.Family = family
		rule.OifName = name
		rule.Table = table
		rule.Priority = rulePrio
		_ = netlink.RuleDel(rule)
	}
	_ = removeLink(name)
}

// removeLink deletes the interface if it still exists; used for best-effort
// cleanup on both Start failure and Close. Never returns an error the
// caller needs to act on.
func removeLink(name string) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return nil
	}
	return netlink.LinkDel(link)
}

func prefixToIPNet(p netip.Prefix) *net.IPNet {
	return &net.IPNet{
		IP:   p.Addr().AsSlice(),
		Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen()),
	}
}

// Close tears down the device and its kernel interface, releasing every
// goroutine/socket/fd it owns. Safe to call once; the manager guarantees a
// Tunnel is closed exactly once.
func (t *Tunnel) Close() {
	if t == nil || t.dev == nil {
		return
	}
	t.dev.Close()
	removeRouting(t.linkName, t.table)
}

// DialContext satisfies privacy.ContextDialer. It dials via the ordinary
// Go network stack (DNS resolution, if any, happens unbound/normally) but
// binds the resulting socket to this tunnel's kernel interface with
// SO_BINDTODEVICE before connecting -- forcing that specific connection's
// egress and ingress through the WireGuard interface regardless of the
// system's normal routing table, without altering the default route or
// affecting any other socket in the process (Plex/DB/local/other Drakkar
// traffic is untouched). There is no fallback path: if the interface is
// down or unreachable, the dial fails outright.
func (t *Tunnel) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d := &net.Dialer{
		Timeout:  t.dialTimeout,
		Resolver: t.dns,
		Control: func(_, _ string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				sockErr = unix.BindToDevice(int(fd), t.linkName)
			}); err != nil {
				return err
			}
			return sockErr
		},
	}
	return d.DialContext(ctx, network, address)
}

// uapiConfig renders cfg into the UAPI text protocol device.IpcSet expects.
// Never logged — callers must treat the returned string itself as a secret.
func uapiConfig(cfg *Config) string {
	var b strings.Builder
	fmt.Fprintf(&b, "private_key=%s\n", cfg.PrivateKeyHex)
	for _, peer := range cfg.Peers {
		fmt.Fprintf(&b, "public_key=%s\n", peer.PublicKeyHex)
		if peer.PresharedKeyHex != "" {
			fmt.Fprintf(&b, "preshared_key=%s\n", peer.PresharedKeyHex)
		}
		fmt.Fprintf(&b, "endpoint=%s\n", peer.Endpoint)
		for _, ip := range peer.AllowedIPs {
			fmt.Fprintf(&b, "allowed_ip=%s\n", ip.String())
		}
		if peer.PersistentKeepalive > 0 {
			fmt.Fprintf(&b, "persistent_keepalive_interval=%s\n", strconv.Itoa(peer.PersistentKeepalive))
		}
	}
	return b.String()
}

// tunnelResolver returns a resolver that sends queries to the config's DNS
// servers over sockets bound to the tunnel interface, or nil (system
// resolver) when the config lists none.
func tunnelResolver(t *Tunnel, servers []netip.Addr) *net.Resolver {
	if len(servers) == 0 {
		return nil
	}
	var next atomic.Uint32
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			server := servers[int(next.Add(1))%len(servers)]
			d := &net.Dialer{
				Timeout: 5 * time.Second,
				Control: func(_, _ string, c syscall.RawConn) error {
					var sockErr error
					if err := c.Control(func(fd uintptr) { sockErr = unix.BindToDevice(int(fd), t.linkName) }); err != nil {
						return err
					}
					return sockErr
				},
			}
			return d.DialContext(ctx, network, net.JoinHostPort(server.String(), "53"))
		},
	}
}

// LastHandshake returns the most recent completed handshake with any peer
// (zero if none yet), read from the device.
func (t *Tunnel) LastHandshake() time.Time {
	if t == nil || t.dev == nil {
		return time.Time{}
	}
	dump, err := t.dev.IpcGet()
	if err != nil {
		return time.Time{}
	}
	var latest time.Time
	for _, line := range strings.Split(dump, "\n") {
		v, ok := strings.CutPrefix(line, "last_handshake_time_sec=")
		if !ok {
			continue
		}
		var sec int64
		if _, err := fmt.Sscan(v, &sec); err == nil && sec > 0 {
			if ts := time.Unix(sec, 0); ts.After(latest) {
				latest = ts
			}
		}
	}
	return latest
}
