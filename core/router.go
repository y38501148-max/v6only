// Package v6core implements IPv6-only forwarding for every domain with AAAA records.
package v6core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/miekg/dns"
)

type Config struct {
	Preferences       Preferences `json:"preferences"`
	Profile           string      `json:"profile"`
	DNS               []string    `json:"dns"`
	IPv6DNS           []string    `json:"ipv6_dns,omitempty"`
	NeteaseIPv6       bool        `json:"netease_ipv6,omitempty"`
	ChatGPTProxy      string      `json:"chatgpt_proxy,omitempty"`
	AllowIPv4Fallback bool        `json:"allow_ipv4_fallback,omitempty"`
	ChatGPTIPv4       bool        `json:"chatgpt_ipv4,omitempty"`
	StatsDB           string      `json:"stats_db,omitempty"`
	Interface         string      `json:"interface"`
	FamilyTimeoutMS   int         `json:"family_timeout_ms"`
	FakeDNS           bool        `json:"fake_dns"`
	Generation        int64       `json:"generation"`
	Race              *RaceConfig `json:"race,omitempty"`
}
type Flow struct {
	Host          string    `json:"host"`
	Remote        string    `json:"remote"`
	Network       string    `json:"network"`
	Reason        string    `json:"reason"`
	Time          time.Time `json:"time"`
	UploadBytes   int64     `json:"upload_bytes"`
	DownloadBytes int64     `json:"download_bytes"`
	counter       interface{ FlowBytes() (int64, int64) }
}
type Result struct {
	V6, V4   []net.IP
	TTL      time.Duration
	partial  bool
	conflict bool
}
type cached struct {
	result Result
	until  time.Time
}
type reverseEntry struct {
	host  string
	until time.Time
}
type Router struct {
	rules          map[string]string
	doh            []dnsSource
	publicSlots    chan struct{}
	recentV6       map[string]v6Observation
	partial        map[string]time.Time
	tuning         atomic.Pointer[Tuning]
	fast           atomic.Int32
	dnsFailures    atomic.Int32
	retryDNS       atomic.Int64
	attempts       atomic.Uint64
	rescued        atomic.Uint64
	hits           atomic.Uint64
	queries        atomic.Uint64
	queryMu        sync.Mutex
	queryCache     map[string]dnsCached
	queryPending   map[string]*dnsPending
	cfg            Config
	ctx            context.Context
	cancel         context.CancelFunc
	control        func(string, string, syscall.RawConn) error
	mu             sync.Mutex
	cache          map[string]cached
	fake           map[string]string
	reverse        map[string]reverseEntry
	fakeReverse    map[string]string
	next           uint32
	flows          []Flow
	connections    map[net.Conn]bool
	healthy        atomic.Bool
	Log            func(Flow)
	LookupOverride func(context.Context, string) (Result, error)
	DialOverride   func(context.Context, string, string) (net.Conn, error)
	Traffic        *TrafficStore
	udpSlots       chan struct{}
	dnsSlots       chan struct{}
	raceWindow     atomic.Uint32
	racePorts      int
}

func New(cfg Config, control func(string, string, syscall.RawConn) error) *Router {
	if cfg.FamilyTimeoutMS <= 0 {
		cfg.FamilyTimeoutMS = 5000
	}
	ctx, cancel := context.WithCancel(context.Background())
	ports := DefaultRacePorts
	if cfg.Race != nil {
		ports = min(cfg.Race.Ports, DefaultRacePorts)
	}
	if cfg.Preferences.Racing == "off" {
		ports = 1
	}
	rules, _ := cfg.Preferences.parseRules()
	switch cfg.Preferences.Mode(cfg.Profile) {
	case "strict":
		cfg.AllowIPv4Fallback = false
	case "fallback":
		cfg.AllowIPv4Fallback = true
	case "dns":
		cfg.FakeDNS = false
		cfg.ChatGPTIPv4 = false
		cfg.ChatGPTProxy = ""
		cfg.AllowIPv4Fallback = false
		rules = nil
	}
	r := &Router{cfg: cfg, rules: rules, partial: map[string]time.Time{}, ctx: ctx, cancel: cancel, control: control, cache: map[string]cached{}, fake: map[string]string{}, reverse: map[string]reverseEntry{}, fakeReverse: map[string]string{}, next: 1, connections: map[net.Conn]bool{}, queryCache: map[string]dnsCached{}, queryPending: map[string]*dnsPending{}, udpSlots: make(chan struct{}, 256), dnsSlots: make(chan struct{}, 32), racePorts: ports}
	r.tuning.Store(&Tuning{Stagger: 25, Alternate: 220, Retry: 10, Hedge: 80})
	// Independent desktop probes should not all reuse the same TIME_WAIT
	// ports or start on the same failing path.
	r.raceWindow.Store(rand.Uint32N((racePortEnd - racePortBase) / racePortStep))
	r.recentV6 = make(map[string]v6Observation)
	r.publicSlots = make(chan struct{}, 48)
	r.doh = r.dohSources()
	return r
}
func (r *Router) Close() {
	r.cancel()
	for _, source := range r.doh {
		source.client.CloseIdleConnections()
	}
	r.mu.Lock()
	connections := make([]net.Conn, 0, len(r.connections))
	for c := range r.connections {
		connections = append(connections, c)
	}
	r.mu.Unlock()
	for _, c := range connections {
		c.Close()
	}
}
func (r *Router) track(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		c.Close()
		return false
	}
	r.connections[c] = true
	return true
}
func (r *Router) untrack(c net.Conn) { r.mu.Lock(); delete(r.connections, c); r.mu.Unlock(); c.Close() }
func (r *Router) record(host string, c net.Conn, network, reason string) Flow {
	classify(c, reason)
	f := Flow{Host: host, Remote: c.RemoteAddr().String(), Network: network, Reason: reason, Time: time.Now()}
	f.counter, _ = c.(interface{ FlowBytes() (int64, int64) })
	r.mu.Lock()
	r.flows = append(r.flows, f)
	if len(r.flows) > 512 {
		r.flows = r.flows[len(r.flows)-512:]
	}
	r.mu.Unlock()
	if r.Log != nil {
		r.Log(f)
	}
	return f
}
func (r *Router) Flows(host string) []Flow {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Flow{}
	for _, f := range r.flows {
		if host == "" || f.Host == host {
			if f.counter != nil {
				f.UploadBytes, f.DownloadBytes = f.counter.FlowBytes()
			}
			out = append(out, f)
		}
	}
	return out
}
func (r *Router) JSONFlows(host string) string { b, _ := json.Marshal(r.Flows(host)); return string(b) }
func (r *Router) socketDial(ctx context.Context, network, address string, sourcePort int) (net.Conn, error) {
	var c net.Conn
	var e error
	if r.DialOverride != nil {
		c, e = r.DialOverride(ctx, network, address)
	} else {
		d := net.Dialer{Control: r.control}
		if sourcePort != 0 {
			d.LocalAddr = &net.TCPAddr{Port: sourcePort}
		}
		c, e = d.DialContext(ctx, network, address)
	}
	if e == nil && r.Traffic != nil {
		c = r.Traffic.Wrap(c)
	}
	return c, e
}
func (r *Router) rawDial(ctx context.Context, network, address string) (net.Conn, error) {
	return r.socketDial(ctx, network, address, 0)
}
func (r *Router) lookup(ctx context.Context, host string) (Result, error) {
	if r.LookupOverride != nil {
		return r.LookupOverride(ctx, host)
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	r.mu.Lock()
	entry, ok := r.cache[host]
	r.mu.Unlock()
	if ok && time.Now().Before(entry.until) {
		traceCache(ctx, "addresses", "hit")
		result := entry.result
		result.TTL = time.Until(entry.until)
		if len(result.V6) == 0 && r.requireV6(host) {
			return result, errNoV6
		}
		return result, nil
	}
	four := make(chan dnsAnswer, 1)
	go func() { four <- r.queryRecords(ctx, host, dns.TypeA) }()
	six := r.queryRecords(ctx, host, dns.TypeAAAA)
	a := <-four
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	if six.err != nil {
		return Result{}, six.err
	}
	path, err := readPath(host, six.msg, dns.TypeAAAA, false)
	if err != nil {
		return Result{}, err
	}
	result := path.result()
	if a.err == nil {
		v4, e := readPath(host, a.msg, dns.TypeA, false)
		if e != nil {
			a.err = e
		} else {
			result.V4 = v4.ips
			result.TTL = min(result.TTL, time.Duration(min(v4.ttl, 60))*time.Second)
		}
	}
	if len(result.V6) == 0 {
		result.partial = six.partial
		result.conflict = six.conflict
		if six.conflict && r.blockConflict(host) {
			return Result{conflict: true, partial: six.partial}, errConflictingDNS
		}
		if r.requireV6(host) {
			return Result{partial: six.partial}, errNoV6
		}
		if a.err != nil {
			return Result{}, a.err
		}
		result.TTL = min(result.TTL, six.lifetime())
	}
	if result.TTL <= 0 {
		return result, nil
	}
	r.mu.Lock()
	if len(r.cache) > 4096 {
		r.cache = map[string]cached{}
	}
	if len(r.reverse) > 8192 {
		r.reverse = map[string]reverseEntry{}
	}
	r.cache[host] = cached{result, time.Now().Add(result.TTL)}
	for _, ip := range append(append([]net.IP{}, result.V6...), result.V4...) {
		entry, ok := r.reverse[ip.String()]
		// Shared CDN IPs are ambiguous. Never redirect a literal address to a
		// different origin based on whichever DNS reply happened to arrive last.
		name := host
		if ok && time.Now().Before(entry.until) && entry.host != host {
			name = ""
		}
		r.reverse[ip.String()] = reverseEntry{name, time.Now().Add(result.TTL)}
	}
	r.mu.Unlock()
	return result, nil
}
func (r *Router) domain(ip string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if host := r.fakeReverse[ip]; host != "" {
		return host
	}
	if entry, ok := r.reverse[ip]; ok && time.Now().Before(entry.until) {
		return entry.host
	}
	return ""
}
func (r *Router) fakeIP(host string) (net.IP, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ip, ok := r.fake[host]; ok {
		return net.ParseIP(ip), nil
	}
	if r.next >= 65534 {
		return nil, errors.New("fake address pool full; restart on network change")
	}
	n := r.next
	r.next++
	ip := net.IPv4(198, 19, byte(n>>8), byte(n))
	r.fake[host] = ip.String()
	r.fakeReverse[ip.String()] = host
	return ip, nil
}
func isFake(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	return ok && netip.MustParsePrefix("198.19.0.0/16").Contains(a.Unmap())
}
func (r *Router) addresses(ctx context.Context, host string) (Result, error) {
	if ip := net.ParseIP(host); ip != nil {
		if domain := r.domain(ip.String()); domain != "" {
			return r.lookup(ctx, domain)
		}
		if isFake(ip) {
			return Result{}, errors.New("unknown fake address")
		}
		if ip.To4() != nil {
			return Result{V4: []net.IP{ip}}, nil
		}
		return Result{V6: []net.IP{ip}}, nil
	}
	return r.lookup(ctx, host)
}

type raceLimitKey struct{}

func (r *Router) family(ctx context.Context, ips []net.IP, port, network string, racePrimary bool) (net.Conn, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(ips) == 0 {
		return nil, errors.New("no addresses")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(r.cfg.FamilyTimeoutMS)*time.Millisecond)
	defer cancel()
	type result struct {
		c net.Conn
		e error
	}
	ch := make(chan result)
	for index, ip := range ips {
		go func() {
			address := net.JoinHostPort(ip.String(), port)
			var c net.Conn
			var e error
			if index == 0 && racePrimary && network == "tcp6" && r.canRace(ip) {
				limit, _ := ctx.Value(raceLimitKey{}).(int)
				if limit == 0 {
					limit = 8
				}
				ports := min(r.racePorts, max(1, limit-len(ips)+1))
				if ports == 1 {
					c, e = r.rawDial(ctx, network, address)
				} else {
					c, e = r.raceN(ctx, address, ports)
				}
			} else {
				c, e = r.rawDial(ctx, network, address)
			}
			select {
			case ch <- result{c, e}:
			case <-ctx.Done():
				if c != nil {
					c.Close()
				}
			}
		}()
	}
	var last error
	for range ips {
		select {
		case v := <-ch:
			if v.e == nil {
				return v.c, nil
			}
			last = v.e
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, last
}
func (r *Router) Dial(ctx context.Context, host, port string) (net.Conn, error) {
	return r.dialTarget(ctx, host, port, nil)
}
func (r *Router) dialTarget(ctx context.Context, host, port string, original net.IP) (net.Conn, error) {
	if r.cfg.ChatGPTProxy != "" && isChatGPT(host) {
		return r.dialChatGPT(ctx, host, port)
	}
	if r.cfg.ChatGPTIPv4 && isChatGPT(host) {
		addresses, e := r.addresses(ctx, host)
		if e != nil {
			return nil, e
		}
		c, e := r.family(ctx, addresses.V4, port, "tcp4", false)
		if e == nil {
			r.recordTCP(ctx, host, c, "tcp4", "chatgpt_ipv4")
		}
		return c, e
	}
	addresses, e := r.forwardTarget(ctx, host, original)
	if e != nil {
		return nil, e
	}
	if len(addresses.V6) > 0 {
		c, e := r.dialIPv6(ctx, host, port, addresses.V6)
		if e != nil {
			if r.canFallback(host) && len(addresses.V4) > 0 && ctx.Err() == nil {
				c, fallbackErr := r.family(ctx, addresses.V4, port, "tcp4", false)
				if fallbackErr == nil {
					r.recordTCP(ctx, host, c, "tcp4", "ipv6_failed_fallback")
					return c, nil
				}
				return nil, fmt.Errorf("IPv6 failed: %v; opted-in IPv4 fallback failed: %w", e, fallbackErr)
			}
			return nil, fmt.Errorf("IPv6 required for %s; IPv4 fallback forbidden: %w", host, e)
		}
		r.recordTCP(ctx, host, c, "tcp6", "ipv6_required")
		return c, nil
	}
	reason := r.v4Reason(host, addresses)
	c, e := r.family(ctx, addresses.V4, port, "tcp4", false)
	if e == nil {
		r.recordTCP(ctx, host, c, "tcp4", reason)
	}
	return c, e
}

// Resolve returns both families without using the system proxy.
func (r *Router) Resolve(ctx context.Context, host string) (Result, error) {
	return r.addresses(ctx, host)
}

func (r *Router) Policy() string {
	if r.Light() {
		return "dns-only"
	}
	if r.cfg.AllowIPv4Fallback {
		return "ipv6-preferred-with-ipv4-fallback"
	}
	return "ipv6-only-unless-no-aaaa"
}
