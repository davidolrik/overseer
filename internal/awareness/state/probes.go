package state

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Probe is a sensor that emits readings to a channel.
// Probes are simpler than the old Sensor interface - they just measure
// and emit readings, without managing state or subscriptions.
type Probe interface {
	// Name returns the probe name
	Name() string

	// Start begins the probe's polling/monitoring
	Start(ctx context.Context, output chan<- SensorReading)

	// Check performs a single check and returns the reading
	Check(ctx context.Context) SensorReading
}

// TCPProbe checks network connectivity via TCP connections
type TCPProbe struct {
	name         string
	targets      []TCPTarget
	timeout      time.Duration
	interval     time.Duration
	logger       *slog.Logger
	sleepMonitor *SleepMonitor
}

// TCPTarget defines a host to check for connectivity
type TCPTarget struct {
	Host    string // Host address (IP or hostname)
	Port    string // Port to connect to
	Network string // "tcp", "tcp4", "tcp6"
}

// DefaultTCPTargets returns the default TCP targets for connectivity checking
func DefaultTCPTargets() []TCPTarget {
	return []TCPTarget{
		// Cloudflare DNS IPv4
		{Host: "1.1.1.1", Port: "443", Network: "tcp4"},
		{Host: "1.0.0.1", Port: "443", Network: "tcp4"},
		// Cloudflare DNS IPv6
		{Host: "2606:4700:4700::1111", Port: "443", Network: "tcp6"},
		{Host: "2606:4700:4700::1001", Port: "443", Network: "tcp6"},
		// Google DNS IPv4
		{Host: "8.8.8.8", Port: "443", Network: "tcp4"},
		{Host: "8.8.4.4", Port: "443", Network: "tcp4"},
		// Google DNS IPv6
		{Host: "2001:4860:4860::8888", Port: "443", Network: "tcp6"},
		{Host: "2001:4860:4860::8844", Port: "443", Network: "tcp6"},
	}
}

// NewTCPProbe creates a new TCP connectivity probe
func NewTCPProbe(logger *slog.Logger, sleepMonitor *SleepMonitor) *TCPProbe {
	if logger == nil {
		logger = slog.Default()
	}
	return &TCPProbe{
		name:         "tcp",
		targets:      DefaultTCPTargets(),
		timeout:      5 * time.Second,
		interval:     10 * time.Second,
		logger:       logger,
		sleepMonitor: sleepMonitor,
	}
}

func (p *TCPProbe) Name() string { return p.name }

func (p *TCPProbe) Start(ctx context.Context, output chan<- SensorReading) {
	go func() {
		// Do an initial check immediately (skip if suppressed)
		if p.sleepMonitor == nil || !p.sleepMonitor.IsSuppressed() {
			reading := p.Check(ctx)
			select {
			case output <- reading:
			case <-ctx.Done():
				return
			}
		}

		ticker := time.NewTicker(p.interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// Skip if suppressed (sleeping or in grace period)
				if p.sleepMonitor != nil && p.sleepMonitor.IsSuppressed() {
					continue
				}
				reading := p.Check(ctx)
				select {
				case output <- reading:
				default:
					// Output buffer full, skip this reading
				}
			}
		}
	}()

	p.logger.Info("TCP probe started", "interval", p.interval)
}

func (p *TCPProbe) Check(ctx context.Context) SensorReading {
	start := time.Now()

	// Create a context with timeout
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	isOnline := false

	// Try each target until one succeeds
	for _, target := range p.targets {
		dialer := net.Dialer{
			Timeout: p.timeout / time.Duration(len(p.targets)),
		}

		addr := net.JoinHostPort(target.Host, target.Port)
		conn, err := dialer.DialContext(ctx, target.Network, addr)
		if err != nil {
			continue
		}

		conn.Close()
		isOnline = true
		break
	}

	return SensorReading{
		Sensor:    p.name,
		Timestamp: time.Now(),
		Online:    &isOnline,
		Latency:   time.Since(start),
	}
}

// IPProbe checks public IP address via HTTP services
type IPProbe struct {
	name      string
	httpURLs  []string      // HTTP "what's my IP" service URLs (the TCP source)
	resolvers []IPResolver  // DNS resolvers (the UDP source)
	timeout   time.Duration
	network   string // "udp4" or "udp6"
	offlineIP string // IP to return when offline
	logger    *slog.Logger

	// Prefix tracking - when > 0, only track the network prefix (e.g., /64 for IPv6)
	// This avoids noise from privacy extension address rotation
	prefixBits int

	// The two detection sources. HTTP services answer over TCP and see the
	// address TCP flows leave through; DNS resolvers answer over UDP and see
	// the address UDP flows leave through. On most networks these are the
	// same address. On carrier-grade NAT, NAT64 and multi-WAN setups they
	// can differ, so each source is tracked on its own and the probe reports
	// both alongside the preferred one. The source functions are fields so
	// tests can stand in for the real network.
	tcpSource func(ctx context.Context) string
	dnsSource func(ctx context.Context) string
	now       func() time.Time

	// lookupHost resolves an HTTP service's hostname (network is "ip4" or
	// "ip6"). Defaults to the system resolver; a field so tests can stand in.
	lookupHost func(ctx context.Context, network, host string) ([]net.IP, error)

	// hostCache remembers the last addresses each service hostname resolved
	// to, so the services stay reachable while the system resolver is down
	// or still coming up after a network change. Guarded by hostMu.
	hostMu    sync.Mutex
	hostCache map[string][]net.IP

	// mu guards everything below.
	mu  sync.Mutex
	tcp addressTracker // hysteresis for the HTTP (TCP) source
	dns addressTracker // hysteresis for the DNS (UDP) source

	// preferredSource names the source whose address is reported as the
	// public address: SourceTCP (default) or SourceDNS.
	preferredSource string

	// sourcesDisagree records that the last time both sources had an
	// address, the addresses differed. While set, the non-preferred source
	// is not allowed to stand in for a dark preferred one, since its answer
	// is known to be a different address. Cleared when the sources agree
	// again or on Reset.
	sourcesDisagree bool
}

// Source names for IPProbe.SetPreferredSource and the public_ip_source setting.
const (
	SourceTCP = "tcp"
	SourceDNS = "dns"
)

// hostResolveTimeout bounds a single hostname lookup for an HTTP service.
// A resolver that is down tends to stall rather than refuse, and the whole
// HTTP check has only a few seconds, so a lookup that has not answered by
// now gives way to the remembered address.
const hostResolveTimeout = 1500 * time.Millisecond

// fillInQuietPeriod is how long a source must have gone without switching
// straight from one address to another before it may stand in for a dark
// preferred source. A NAT pool that hands out a different address every few
// checks never qualifies, so it cannot drag the reported address around
// while the preferred source is still coming up.
const fillInQuietPeriod = 30 * time.Second

// addressTracker applies hysteresis to one source of address readings. A
// change away from the stable address is accepted only after stabilityCount
// consecutive identical readings; until then the stable address is returned.
// A reading of "" (nothing detected) is treated like any other candidate: one
// failed check is held over, repeated failure is accepted and surfaces as a
// loss. The first address seen after start, reset or a loss is accepted
// immediately.
type addressTracker struct {
	name           string
	logger         *slog.Logger
	now            func() time.Time
	stableIP       string
	pendingIP      string
	pendingCount   int
	stabilityCount int // e.g., 2

	// switchedAt is when the stable address last changed straight from one
	// address to another, the signature of a NAT pool or a flapping uplink.
	// Zero if that has never happened. A loss and a later new address is
	// an ordinary network change and does not count.
	switchedAt time.Time
}

func (t *addressTracker) apply(newIP string) string {
	// If no stable IP yet, accept immediately
	if t.stableIP == "" {
		t.stableIP = newIP
		t.pendingIP = ""
		t.pendingCount = 0
		return newIP
	}

	// If same as stable IP, reset pending state
	if newIP == t.stableIP {
		t.pendingIP = ""
		t.pendingCount = 0
		return t.stableIP
	}

	// Different IP - apply hysteresis
	if newIP == t.pendingIP {
		t.pendingCount++
		if t.pendingCount >= t.stabilityCount {
			// Stable enough - accept the change
			if t.logger != nil {
				t.logger.Debug("IP change accepted after hysteresis",
					"source", t.name, "old", t.stableIP, "new", newIP, "count", t.pendingCount)
			}
			if newIP != "" {
				t.switchedAt = t.clock()
			}
			t.stableIP = newIP
			t.pendingIP = ""
			t.pendingCount = 0
			return newIP
		}
		// Not stable enough yet
		if t.logger != nil {
			t.logger.Debug("IP change pending hysteresis",
				"source", t.name, "stable", t.stableIP, "pending", t.pendingIP, "count", t.pendingCount)
		}
		return t.stableIP
	}

	// New pending IP - start counting
	t.pendingIP = newIP
	t.pendingCount = 1
	return t.stableIP
}

// switchedWithin reports whether the stable address changed straight from one
// address to another less than d ago.
func (t *addressTracker) switchedWithin(d time.Duration) bool {
	return !t.switchedAt.IsZero() && t.clock().Sub(t.switchedAt) < d
}

func (t *addressTracker) reset() {
	t.stableIP = ""
	t.pendingIP = ""
	t.pendingCount = 0
	t.switchedAt = time.Time{}
}

func (t *addressTracker) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// IPResolver defines a DNS resolver for public IP detection
type IPResolver struct {
	ResolverAddr string // DNS server address (direct IP, e.g., "208.67.222.222:53")
	Hostname     string // Hostname to query
	QueryType    string // "A", "TXT", or "AAAA"
}

// DefaultIPv4HTTPURLs returns the default HTTP services for IPv4 detection
// These services return the client's public IP as plain text
func DefaultIPv4HTTPURLs() []string {
	return []string{
		"https://api.ipify.org",
		"https://ifconfig.me/ip",
		"https://icanhazip.com",
		"https://ipinfo.io/ip",
		"https://checkip.amazonaws.com",
	}
}

// DefaultIPv6HTTPURLs returns the default HTTP services for IPv6 detection
func DefaultIPv6HTTPURLs() []string {
	return []string{
		"https://api6.ipify.org",
		"https://ifconfig.me/ip",
		"https://icanhazip.com",
		"https://v6.ident.me",
		"https://v6.ipinfo.io/ip",
	}
}

// DefaultIPv4Resolvers returns DNS resolvers for IPv4 detection (the UDP source)
func DefaultIPv4Resolvers() []IPResolver {
	return []IPResolver{
		{ResolverAddr: "208.67.222.222:53", Hostname: "myip.opendns.com.", QueryType: "A"},
		{ResolverAddr: "208.67.220.220:53", Hostname: "myip.opendns.com.", QueryType: "A"},
		{ResolverAddr: "216.239.32.10:53", Hostname: "o-o.myaddr.l.google.com.", QueryType: "TXT"},
		{ResolverAddr: "193.108.88.1:53", Hostname: "whoami.akamai.net.", QueryType: "A"},
	}
}

// DefaultIPv6Resolvers returns DNS resolvers for IPv6 detection (the UDP source)
func DefaultIPv6Resolvers() []IPResolver {
	return []IPResolver{
		{ResolverAddr: "[2620:119:35::35]:53", Hostname: "myip.opendns.com.", QueryType: "AAAA"},
		{ResolverAddr: "[2620:119:53::53]:53", Hostname: "myip.opendns.com.", QueryType: "AAAA"},
		{ResolverAddr: "[2001:4860:4802:32::a]:53", Hostname: "o-o.myaddr.l.google.com.", QueryType: "TXT"},
	}
}

// NewIPv4Probe creates a new IPv4 address probe
func NewIPv4Probe(logger *slog.Logger) *IPProbe {
	if logger == nil {
		logger = slog.Default()
	}
	return newIPProbe(&IPProbe{
		name:      "public_ipv4",
		httpURLs:  DefaultIPv4HTTPURLs(),
		resolvers: DefaultIPv4Resolvers(),
		timeout:   10 * time.Second,
		network:   "udp4",
		offlineIP: "169.254.0.0",
		logger:    logger,
	}, 2)
}

// NewIPv6Probe creates a new IPv6 address probe
func NewIPv6Probe(logger *slog.Logger) *IPProbe {
	if logger == nil {
		logger = slog.Default()
	}
	return newIPProbe(&IPProbe{
		name:       "public_ipv6",
		httpURLs:   DefaultIPv6HTTPURLs(),
		resolvers:  DefaultIPv6Resolvers(),
		timeout:    10 * time.Second,
		network:    "udp6",
		offlineIP:  "fe80::",
		logger:     logger,
		prefixBits: 64, // Only track /64 prefix to avoid privacy extension noise
	}, 4) // Higher stability count than IPv4 to filter brief network hiccups
}

// newIPProbe wires up the detection sources and their hysteresis trackers.
// stabilityCount is how many consecutive checks a changed address must be
// seen in before either source accepts it.
func newIPProbe(p *IPProbe, stabilityCount int) *IPProbe {
	p.now = time.Now
	p.tcpSource = p.checkHTTP
	p.dnsSource = p.checkDNS
	p.lookupHost = net.DefaultResolver.LookupIP
	p.hostCache = make(map[string][]net.IP)
	p.preferredSource = SourceTCP
	p.tcp = addressTracker{name: SourceTCP, logger: p.logger, now: p.clock, stabilityCount: stabilityCount}
	p.dns = addressTracker{name: SourceDNS, logger: p.logger, now: p.clock, stabilityCount: stabilityCount}
	return p
}

// clock returns the probe's idea of now, so the trackers follow a test clock
// installed after construction.
func (p *IPProbe) clock() time.Time {
	return p.now()
}

// SetPreferredSource selects which detection source's address is reported
// as the public address: SourceTCP or SourceDNS. Anything else keeps the
// current preference.
func (p *IPProbe) SetPreferredSource(source string) {
	if source != SourceTCP && source != SourceDNS {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.preferredSource = source
}

func (p *IPProbe) Name() string { return p.name }

func (p *IPProbe) Start(ctx context.Context, output chan<- SensorReading) {
	// IP probes don't poll continuously - they're checked on demand
	// or when triggered by network changes
	p.logger.Debug("IP probe ready", "name", p.name)
}

// normalizeToPrefix extracts the network prefix from an IP address
// For example, with prefixBits=64: "2a05:f6c3:dd4d:0:1234:5678:9abc:def0" -> "2a05:f6c3:dd4d::"
func (p *IPProbe) normalizeToPrefix(ipStr string) string {
	if p.prefixBits <= 0 {
		return ipStr
	}

	ip := net.ParseIP(ipStr)
	if ip == nil {
		return ipStr
	}

	// Create a mask for the prefix
	var mask net.IPMask
	if ip.To4() != nil {
		mask = net.CIDRMask(p.prefixBits, 32)
	} else {
		mask = net.CIDRMask(p.prefixBits, 128)
	}

	// Apply the mask to get just the network portion
	network := ip.Mask(mask)
	if network == nil {
		return ipStr
	}

	return network.String()
}

// checkHTTP queries HTTP "what's my IP" services and returns the consensus IP.
// Queries all services in parallel and returns the IP an absolute majority
// of the services agree on (see collectMajority).
func (p *IPProbe) checkHTTP(ctx context.Context) string {
	if len(p.httpURLs) == 0 {
		return ""
	}

	// Create HTTP client with appropriate transport for IPv4/IPv6. Hostnames
	// are resolved here rather than by the dialer so the remembered addresses
	// can stand in for a dead resolver; TLS still verifies the hostname.
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			// Force IPv4 or IPv6 based on probe type
			tcpNetwork := "tcp4"
			if p.network == "udp6" {
				tcpNetwork = "tcp6"
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := p.resolveHost(ctx, host)
			if err != nil {
				return nil, err
			}
			dialer := &net.Dialer{Timeout: 5 * time.Second}
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, tcpNetwork, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
			}
			return nil, fmt.Errorf("no address for %s accepted a connection", host)
		},
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   5 * time.Second,
	}

	// Query all services in parallel; an empty reply signals failure
	results := make(chan string, len(p.httpURLs))

	for _, url := range p.httpURLs {
		go func(url string) {
			req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
			if err != nil {
				results <- ""
				return
			}

			resp, err := client.Do(req)
			if err != nil {
				p.logger.Debug("HTTP IP check failed", "url", url, "error", err)
				results <- ""
				return
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				p.logger.Debug("HTTP IP check non-200", "url", url, "status", resp.StatusCode)
				results <- ""
				return
			}

			// Read response (limit to 64 bytes - an IP address is much smaller)
			body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
			if err != nil {
				results <- ""
				return
			}

			ipStr := strings.TrimSpace(string(body))

			// Validate it's a proper IP address
			ip := net.ParseIP(ipStr)
			if ip == nil {
				p.logger.Debug("HTTP IP check invalid response", "url", url, "response", ipStr)
				results <- ""
				return
			}

			// For IPv4 probe, ensure we got an IPv4 address
			if p.network == "udp4" && ip.To4() == nil {
				p.logger.Debug("HTTP IP check returned IPv6 for IPv4 probe", "url", url, "ip", ipStr)
				results <- ""
				return
			}

			// For IPv6 probe, ensure we got an IPv6 address
			if p.network == "udp6" && ip.To4() != nil {
				p.logger.Debug("HTTP IP check returned IPv4 for IPv6 probe", "url", url, "ip", ipStr)
				results <- ""
				return
			}

			results <- ipStr
		}(url)
	}

	return p.collectMajority(ctx, "HTTP", results, len(p.httpURLs))
}

// resolveHost returns the addresses for an HTTP service's hostname. A fresh
// answer from the system resolver is remembered and returned; when the lookup
// fails or stalls past hostResolveTimeout, the remembered addresses stand in,
// so a resolver that is the last thing to come up after a network change
// does not keep the TCP source dark.
func (p *IPProbe) resolveHost(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}

	family := p.family()

	lookupCtx, cancel := context.WithTimeout(ctx, hostResolveTimeout)
	defer cancel()
	ips, err := p.lookupHost(lookupCtx, family, host)
	if err == nil && len(ips) > 0 {
		ips = sortedIPs(ips)
		p.hostMu.Lock()
		p.hostCache[host] = ips
		p.hostMu.Unlock()
		return ips, nil
	}

	p.hostMu.Lock()
	remembered, ok := p.hostCache[host]
	p.hostMu.Unlock()
	if ok {
		p.logger.Debug("Hostname lookup failed, using remembered addresses",
			"sensor", p.name, "host", host, "addresses", remembered, "error", err)
		return remembered, nil
	}
	if err == nil {
		err = fmt.Errorf("no %s address for %s", family, host)
	}
	return nil, err
}

// family returns the address family this probe works in: "ip4" or "ip6".
func (p *IPProbe) family() string {
	if p.network == "udp6" {
		return "ip6"
	}
	return "ip4"
}

// HostCache returns a copy of the remembered service addresses, keyed by
// hostname, for persistence. Address lists are sorted so that an unchanged
// set compares equal regardless of the order a resolver returned it in.
func (p *IPProbe) HostCache() map[string][]net.IP {
	p.hostMu.Lock()
	defer p.hostMu.Unlock()
	out := make(map[string][]net.IP, len(p.hostCache))
	for host, ips := range p.hostCache {
		out[host] = sortedIPs(ips)
	}
	return out
}

// RestoreHostCache seeds the remembered service addresses, typically from a
// previous run, so the HTTP services are reachable before the system
// resolver has answered once. Entries learned later replace these.
func (p *IPProbe) RestoreHostCache(entries map[string][]net.IP) {
	p.hostMu.Lock()
	defer p.hostMu.Unlock()
	for host, ips := range entries {
		if len(ips) > 0 {
			p.hostCache[host] = sortedIPs(ips)
		}
	}
}

// sortedIPs returns a sorted copy of ips.
func sortedIPs(ips []net.IP) []net.IP {
	out := make([]net.IP, len(ips))
	copy(out, ips)
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// collectMajority reads one reply per voter from results (an empty reply is
// a failed voter) and returns the address an absolute majority of all total
// voters agree on. It returns as soon as such an address exists, since the
// remaining replies cannot overturn it, and gives up when every voter has
// answered, the window closes or ctx ends.
//
// Anything short of an absolute majority is reported as "" so the caller
// keeps its last stable value. A relative majority of the replies that
// arrived is not enough: on a carrier-grade NAT that spreads flows over
// several egress addresses, two voters landing on the same minority address
// while others time out is a common sight, not a change. The same rule for
// both sources also means a NAT pool that answers differently per query
// reads as "unknown" instead of as a new address on every check.
func (p *IPProbe) collectMajority(ctx context.Context, source string, results <-chan string, total int) string {
	votes := make(map[string]int)
	timeout := time.After(6 * time.Second)
	received := 0
	valid := 0
collect:
	for received < total {
		select {
		case ip := <-results:
			received++
			if ip != "" {
				valid++
				votes[ip]++
				if votes[ip]*2 > total {
					p.logger.Debug("IP consensus reached", "source", source, "sensor", p.name, "ip", ip, "votes", votes[ip])
					return ip
				}
			}
		case <-ctx.Done():
			return ""
		case <-timeout:
			break collect
		}
	}

	if len(votes) > 0 {
		p.logger.Debug("IP detection failed to reach consensus", "source", source, "sensor", p.name, "votes", votes, "valid", valid)
	}

	return ""
}

// checkDNS queries DNS resolvers and returns the IP an absolute majority of
// them agree on (see collectMajority). Uses direct IP addresses for the DNS
// servers, so it works even when system DNS is broken.
func (p *IPProbe) checkDNS(ctx context.Context) string {
	if len(p.resolvers) == 0 {
		return ""
	}

	results := make(chan string, len(p.resolvers))

	for _, resolver := range p.resolvers {
		go func(r IPResolver) {
			results <- p.queryResolver(ctx, r)
		}(resolver)
	}

	return p.collectMajority(ctx, "DNS", results, len(p.resolvers))
}

// queryResolver queries a single DNS resolver for the public IP
func (p *IPProbe) queryResolver(ctx context.Context, r IPResolver) string {
	// Create a custom resolver using the direct IP address
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{Timeout: 5 * time.Second}
			// Use the resolver's direct IP address
			return d.DialContext(ctx, network, r.ResolverAddr)
		},
	}

	switch r.QueryType {
	case "A":
		ips, err := resolver.LookupIP(ctx, "ip4", r.Hostname)
		if err != nil || len(ips) == 0 {
			p.logger.Debug("DNS A lookup failed", "resolver", r.ResolverAddr, "hostname", r.Hostname, "error", err)
			return ""
		}
		return ips[0].String()

	case "AAAA":
		ips, err := resolver.LookupIP(ctx, "ip6", r.Hostname)
		if err != nil || len(ips) == 0 {
			p.logger.Debug("DNS AAAA lookup failed", "resolver", r.ResolverAddr, "hostname", r.Hostname, "error", err)
			return ""
		}
		return ips[0].String()

	case "TXT":
		txts, err := resolver.LookupTXT(ctx, r.Hostname)
		if err != nil || len(txts) == 0 {
			p.logger.Debug("DNS TXT lookup failed", "resolver", r.ResolverAddr, "hostname", r.Hostname, "error", err)
			return ""
		}
		// TXT records contain the IP as the value
		ipStr := strings.TrimSpace(txts[0])
		// Remove any surrounding quotes
		ipStr = strings.Trim(ipStr, "\"")
		ip := net.ParseIP(ipStr)
		if ip == nil {
			p.logger.Debug("DNS TXT returned invalid IP", "resolver", r.ResolverAddr, "response", ipStr)
			return ""
		}
		return ip.String()

	default:
		return ""
	}
}

// Reset forgets both sources' stable addresses and any recorded
// disagreement, so the next detected address is accepted immediately. Used
// when the network is known to have changed underneath us (system sleep),
// where holding the old address over would be misleading.
func (p *IPProbe) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tcp.reset()
	p.dns.reset()
	p.sourcesDisagree = false
}

// choose picks the address to report from the two sources' stable addresses.
// The preferred source wins whenever it has an address. The other source
// stands in only when the two are not known to disagree and it has not
// itself switched addresses recently; otherwise the address is unknown,
// which is more honest than an address the preferred source would never
// have reported. Caller holds p.mu.
func (p *IPProbe) choose(tcpIP, dnsIP string) string {
	if tcpIP != "" && dnsIP != "" {
		p.sourcesDisagree = tcpIP != dnsIP
		if p.sourcesDisagree {
			p.logger.Debug("IP sources disagree", "sensor", p.name, "tcp", tcpIP, "dns", dnsIP)
		}
	}

	preferred, other, otherTracker := tcpIP, dnsIP, &p.dns
	if p.preferredSource == SourceDNS {
		preferred, other, otherTracker = dnsIP, tcpIP, &p.tcp
	}

	if preferred != "" {
		return preferred
	}
	if other == "" || p.sourcesDisagree || otherTracker.switchedWithin(fillInQuietPeriod) {
		return ""
	}
	p.logger.Debug("Preferred IP source is dark, using the other source",
		"sensor", p.name, "preferred", p.preferredSource, "ip", other)
	return other
}

// Check runs both detection sources and returns the public address reading.
// CheckAll additionally returns the per-source readings.
func (p *IPProbe) Check(ctx context.Context) SensorReading {
	return p.CheckAll(ctx)[0]
}

// CheckAll runs both detection sources in parallel and returns three readings:
// the public address (first), then the TCP source's and the DNS source's own
// addresses as "<sensor>_tcp" and "<sensor>_dns". Every address goes through
// its source's hysteresis, so a single odd check cannot flip any of them.
func (p *IPProbe) CheckAll(ctx context.Context) []SensorReading {
	start := time.Now()

	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	var tcpDetected, dnsDetected string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		tcpDetected = p.tcpSource(ctx)
	}()
	go func() {
		defer wg.Done()
		dnsDetected = p.dnsSource(ctx)
	}()
	wg.Wait()

	p.mu.Lock()
	tcpIP := p.tcp.apply(tcpDetected)
	dnsIP := p.dns.apply(dnsDetected)
	chosen := p.choose(tcpIP, dnsIP)
	p.mu.Unlock()

	latency := time.Since(start)
	return []SensorReading{
		p.reading(p.name, chosen, latency),
		p.reading(p.name+"_"+SourceTCP, tcpIP, latency),
		p.reading(p.name+"_"+SourceDNS, dnsIP, latency),
	}
}

// reading builds the sensor reading for one address, normalized to the
// configured prefix. An empty address is reported as the offline address.
func (p *IPProbe) reading(sensor, ip string, latency time.Duration) SensorReading {
	if ip == "" {
		// No address - report the offline address
		ip = p.offlineIP
	}
	if p.prefixBits > 0 {
		ip = p.normalizeToPrefix(ip)
	}
	return SensorReading{
		Sensor:    sensor,
		Timestamp: time.Now(),
		IP:        net.ParseIP(ip),
		Value:     ip,
		Latency:   latency,
	}
}

// NetworkMonitorProbe watches for network changes and triggers checks
type NetworkMonitorProbe struct {
	name     string
	interval time.Duration // Polling interval for platforms without events
	logger   *slog.Logger

	// For triggering IP checks
	ipv4Probe      *IPProbe
	ipv6Probe      *IPProbe
	localIPv4Probe *LocalIPProbe

	// Sleep/wake awareness
	sleepMonitor *SleepMonitor

	mu            sync.Mutex
	lastCheckTime time.Time
	minInterval   time.Duration // Minimum time between checks (debounce)
}

// NewNetworkMonitorProbe creates a new network monitor probe
func NewNetworkMonitorProbe(ipv4 *IPProbe, ipv6 *IPProbe, localIPv4 *LocalIPProbe, sleepMonitor *SleepMonitor, logger *slog.Logger) *NetworkMonitorProbe {
	if logger == nil {
		logger = slog.Default()
	}
	return &NetworkMonitorProbe{
		name:           "network_monitor",
		interval:       5 * time.Second,
		logger:         logger,
		ipv4Probe:      ipv4,
		ipv6Probe:      ipv6,
		localIPv4Probe: localIPv4,
		sleepMonitor:   sleepMonitor,
		minInterval:    2 * time.Second,
	}
}

func (p *NetworkMonitorProbe) Name() string { return p.name }

func (p *NetworkMonitorProbe) Start(ctx context.Context, output chan<- SensorReading) {
	go func() {
		// Do an initial check immediately so IP sensors are populated early
		if p.sleepMonitor == nil || !p.sleepMonitor.IsSuppressed() {
			p.checkAndEmit(ctx, output)
		}

		ticker := time.NewTicker(p.interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// On each tick, check IPs and emit readings
				p.checkAndEmit(ctx, output)
			}
		}
	}()

	p.logger.Info("Network monitor probe started", "interval", p.interval)
}

func (p *NetworkMonitorProbe) checkAndEmit(ctx context.Context, output chan<- SensorReading) {
	// Skip checks during sleep and wake grace period
	if p.sleepMonitor != nil && p.sleepMonitor.IsSuppressed() {
		return
	}

	// Debounce rapid checks
	p.mu.Lock()
	if time.Since(p.lastCheckTime) < p.minInterval {
		p.mu.Unlock()
		return
	}
	p.lastCheckTime = time.Now()
	p.mu.Unlock()

	// Check local IPv4 first (fastest, no network needed)
	if p.localIPv4Probe != nil {
		reading := p.localIPv4Probe.Check(ctx)
		select {
		case output <- reading:
		default:
		}
	}

	// Check public IPv4, reporting the per-source addresses as well
	if p.ipv4Probe != nil {
		for _, reading := range p.ipv4Probe.CheckAll(ctx) {
			select {
			case output <- reading:
			default:
			}
		}
	}

	// Check public IPv6, reporting the per-source addresses as well
	if p.ipv6Probe != nil {
		for _, reading := range p.ipv6Probe.CheckAll(ctx) {
			select {
			case output <- reading:
			default:
			}
		}
	}
}

func (p *NetworkMonitorProbe) Check(ctx context.Context) SensorReading {
	// NetworkMonitor doesn't produce its own readings
	return SensorReading{
		Sensor:    p.name,
		Timestamp: time.Now(),
	}
}

// TriggerCheck forces an immediate IP check (called externally)
func (p *NetworkMonitorProbe) TriggerCheck(ctx context.Context, output chan<- SensorReading) {
	p.checkAndEmit(ctx, output)
}

// LocalIPProbe detects the local LAN IP address
type LocalIPProbe struct {
	name    string
	network string // "ip4" or "ip6"
	logger  *slog.Logger
}

// NewLocalIPv4Probe creates a probe that detects the local IPv4 LAN address
func NewLocalIPv4Probe(logger *slog.Logger) *LocalIPProbe {
	if logger == nil {
		logger = slog.Default()
	}
	return &LocalIPProbe{
		name:    "local_ipv4",
		network: "udp4",
		logger:  logger,
	}
}

// NewLocalIPv6Probe creates a probe that detects the local IPv6 LAN address
func NewLocalIPv6Probe(logger *slog.Logger) *LocalIPProbe {
	if logger == nil {
		logger = slog.Default()
	}
	return &LocalIPProbe{
		name:    "local_ipv6",
		network: "udp6",
		logger:  logger,
	}
}

func (p *LocalIPProbe) Name() string { return p.name }

func (p *LocalIPProbe) Start(ctx context.Context, output chan<- SensorReading) {
	// Local IP probes are checked on demand, not continuously polled
	p.logger.Debug("Local IP probe ready", "name", p.name)
}

func (p *LocalIPProbe) Check(ctx context.Context) SensorReading {
	start := time.Now()

	localIP := p.getLocalIP()

	if localIP == "" {
		return SensorReading{
			Sensor:    p.name,
			Timestamp: time.Now(),
			Latency:   time.Since(start),
			Error:     fmt.Errorf("could not determine local IP"),
		}
	}

	return SensorReading{
		Sensor:    p.name,
		Timestamp: time.Now(),
		IP:        net.ParseIP(localIP),
		Value:     localIP,
		Latency:   time.Since(start),
	}
}

// getLocalIP returns the local IP address used to reach the internet
func (p *LocalIPProbe) getLocalIP() string {
	// Use a well-known external address to determine which local interface
	// would be used. We don't actually send any data - just let the OS
	// choose the right source address.
	var target string
	if p.network == "udp6" {
		target = "[2001:4860:4860::8888]:80" // Google DNS IPv6
	} else {
		target = "8.8.8.8:80" // Google DNS IPv4
	}

	conn, err := net.Dial(p.network, target)
	if err != nil {
		p.logger.Debug("Failed to determine local IP", "error", err)
		return ""
	}
	defer conn.Close()

	localAddr := conn.LocalAddr().(*net.UDPAddr)
	return localAddr.IP.String()
}

// EnvProbe reads environment variables
type EnvProbe struct {
	name    string
	varName string
}

// NewEnvProbe creates a probe that reads an environment variable
func NewEnvProbe(varName string) *EnvProbe {
	return &EnvProbe{
		name:    "env:" + varName,
		varName: varName,
	}
}

func (p *EnvProbe) Name() string { return p.name }

func (p *EnvProbe) Start(ctx context.Context, output chan<- SensorReading) {
	// Env probes are checked on demand, not polled
}

func (p *EnvProbe) Check(ctx context.Context) SensorReading {
	value := os.Getenv(p.varName)
	return SensorReading{
		Sensor:    p.name,
		Value:     value,
		Timestamp: time.Now(),
	}
}
