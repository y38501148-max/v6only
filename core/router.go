// Package v6core implements IPv6-only forwarding for every domain with AAAA records.
package v6core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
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
	V6, V4 []net.IP
	TTL    time.Duration
}
type cached struct {
	result Result
	until  time.Time
}
type reverseEntry struct {
	host  string
	until time.Time
}
type dnsCached struct {
	stored time.Time
	msg    *dns.Msg
	err    error
	until  time.Time
}
type dnsPending struct {
	done chan struct{}
	msg  *dns.Msg
	err  error
}
type Router struct {
	rules          map[string]string
	doh            *http.Client
	dohAlternate   *http.Client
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
	r.tuning.Store(&Tuning{Stagger: 25, Alternate: 250, Retry: 20})
	r.doh = r.dohClient(false)
	if cfg.Preferences.DoH {
		r.dohAlternate = r.dohClient(true)
	}
	return r
}
func (r *Router) Close() {
	r.cancel()
	if r.doh != nil {
		r.doh.CloseIdleConnections()
	}
	if r.dohAlternate != nil {
		r.dohAlternate.CloseIdleConnections()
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
func (r *Router) query(ctx context.Context, host string, qtype uint16) (*dns.Msg, error) {
	key := fmt.Sprintf("%s/%d", strings.ToLower(strings.TrimSuffix(host, ".")), qtype)
	m, err := r.cachedQuery(ctx, key, func() (*dns.Msg, error) { return r.queryOnce(ctx, host, qtype) })
	// Downstream caches must not retain an empty CDN result after we retry.
	if err == nil && qtype == dns.TypeAAAA && !hasAAAA(m) {
		for _, rr := range m.Ns {
			if soa, ok := rr.(*dns.SOA); ok {
				soa.Hdr.Ttl = min(soa.Hdr.Ttl, uint32(negativeWindow/time.Second))
				soa.Minttl = min(soa.Minttl, soa.Hdr.Ttl)
			}
		}
	}
	return m, err
}
func (r *Router) cachedQuery(ctx context.Context, key string, lookup func() (*dns.Msg, error)) (*dns.Msg, error) {
	r.queries.Add(1)
	r.queryMu.Lock()
	if cached, ok := r.queryCache[key]; ok && time.Now().Before(cached.until) {
		r.queryMu.Unlock()
		if cached.msg != nil {
			r.hits.Add(1)
			m := cached.msg.Copy()
			elapsed := uint32(time.Since(cached.stored) / time.Second)
			for _, section := range [][]dns.RR{m.Answer, m.Ns, m.Extra} {
				for _, rr := range section {
					h := rr.Header()
					if h.Rrtype != dns.TypeOPT {
						h.Ttl -= min(h.Ttl, elapsed)
					}
				}
			}
			return m, cached.err
		}
		return nil, cached.err
	}
	if pending := r.queryPending[key]; pending != nil {
		r.queryMu.Unlock()
		select {
		case <-pending.done:
			if pending.msg != nil {
				return pending.msg.Copy(), pending.err
			}
			return nil, pending.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	pending := &dnsPending{done: make(chan struct{})}
	r.queryPending[key] = pending
	r.queryMu.Unlock()
	msg, e := lookup()
	ttl := time.Second
	if e == nil {
		ttl = 30 * time.Second
		if len(msg.Question) == 1 && msg.Question[0].Qtype == dns.TypeAAAA && !hasAAAA(msg) {
			ttl = negativeWindow
		}
		for _, rr := range append(append([]dns.RR{}, msg.Answer...), msg.Ns...) {
			v := time.Duration(rr.Header().Ttl) * time.Second
			if soa, ok := rr.(*dns.SOA); ok {
				v = min(v, time.Duration(soa.Minttl)*time.Second)
			}
			if v < ttl {
				ttl = v
			}
		}

	}
	r.queryMu.Lock()
	if len(r.queryCache) > 8192 {
		r.queryCache = map[string]dnsCached{}
	}
	// A losing speculative query is canceled as soon as a connection succeeds.
	// Its cancellation is not a DNS failure to cache for the next connection.
	if ctx.Err() == nil && ttl > 0 {
		r.queryCache[key] = dnsCached{stored: time.Now(), msg: msg, err: e, until: time.Now().Add(ttl)}
	}
	pending.msg = msg
	pending.err = e
	delete(r.queryPending, key)
	close(pending.done)
	r.queryMu.Unlock()
	if msg != nil {
		return msg.Copy(), e
	}
	return nil, e
}
func (r *Router) queryOnce(ctx context.Context, host string, qtype uint16) (*dns.Msg, error) {
	if qtype == dns.TypeAAAA && r.rule(host) == "ipv4" {
		q := new(dns.Msg)
		q.SetQuestion(dns.Fqdn(host), qtype)
		return new(dns.Msg).SetReply(q), nil
	}
	if qtype == dns.TypeAAAA && r.cfg.NeteaseIPv6 && !r.cfg.Preferences.DoH && neteaseCDNAlias(host) != "" {
		if answer, err := r.neteaseAAAA(ctx, host); err == nil {
			return answer, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if qtype == dns.TypeAAAA && r.cfg.ChatGPTProxy == "" && r.cfg.ChatGPTIPv4 && isChatGPT(host) {
		q := new(dns.Msg)
		q.SetQuestion(dns.Fqdn(host), qtype)
		a := new(dns.Msg)
		a.SetReply(q)
		return a, nil
	}
	normalized := strings.ToLower(strings.TrimSuffix(host, "."))
	if qtype == dns.TypeAAAA && len(r.cfg.IPv6DNS) > 0 && !campusDomain(normalized) {
		campus, e := r.queryServers(ctx, host, qtype, r.cfg.DNS, false)
		if e == nil {
			for _, rr := range campus.Answer {
				if _, ok := rr.(*dns.AAAA); ok {
					return campus, nil
				}
			}
		}
		// Supplement missing public AAAA records, but do not turn a working
		// network resolver's NODATA into SERVFAIL when public DNS is blocked.
		// Leave room for a one-second TCP retry while remaining below
		// Android's DNS retry interval.
		checkCtx := ctx
		if e == nil {
			var cancel context.CancelFunc
			checkCtx, cancel = context.WithTimeout(ctx, 1500*time.Millisecond)
			defer cancel()
		}
		public, publicErr := r.supplementalAAAA(checkCtx, host)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if e == nil && (publicErr != nil || public.Rcode == dns.RcodeNameError) {
			return campus, nil
		}
		return public, publicErr
	}
	return r.queryServers(ctx, host, qtype, r.cfg.DNS, false)
}

// Supplemental resolvers can be reachable over only one transport. Race their
// TCP/UDP queries within the caller's budget so one dropped SYN cannot consume
// all the time before UDP or the second resolver gets a chance.
func (r *Router) queryPublicServers(ctx context.Context, host string, qtype uint16, servers []string) (*dns.Msg, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		msg *dns.Msg
		err error
	}
	results := make(chan answer, 2*len(servers))
	for _, server := range servers {
		for _, proto := range []string{"tcp", "udp"} {
			go func(server, proto string) {
				m, e := r.exchangeDNS(ctx, host, qtype, server, proto)
				results <- answer{m, e}
			}(server, proto)
		}
	}
	var valid *dns.Msg
	var last error
	for range 2 * len(servers) {
		select {
		case a := <-results:
			if a.err != nil {
				last = a.err
				continue
			}
			// NODATA from one resolver must not hide an AAAA response from
			// another. Keep it only if none of the remaining queries finds one.
			for _, rr := range a.msg.Answer {
				if rr.Header().Rrtype == qtype {
					return a.msg, nil
				}
			}
			if valid == nil || a.msg.Rcode == dns.RcodeSuccess {
				valid = a.msg
			}
		case <-ctx.Done():
			if valid != nil {
				return valid, nil
			}
			return nil, ctx.Err()
		}
	}
	if valid != nil {
		return valid, nil
	}
	return nil, fmt.Errorf("DNS lookup %s: %w", host, last)
}

func (r *Router) exchangeDNS(ctx context.Context, host string, qtype uint16, server, proto string) (*dns.Msg, error) {
	return r.exchangeDNSSubnet(ctx, host, qtype, server, proto, nil)
}

func (r *Router) exchangeDNSSubnet(ctx context.Context, host string, qtype uint16, server, proto string, subnet net.IP) (*dns.Msg, error) {
	if _, _, e := net.SplitHostPort(server); e != nil {
		server = net.JoinHostPort(server, "53")
	}
	q := new(dns.Msg)
	q.SetQuestion(dns.Fqdn(host), qtype)
	q.SetEdns0(1232, false)
	if subnet != nil {
		q.IsEdns0().Option = append(q.IsEdns0().Option, &dns.EDNS0_SUBNET{
			Code: dns.EDNS0SUBNET, Family: 2, SourceNetmask: 24,
			Address: append(net.IP(nil), subnet...),
		})
	}
	sub, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, e := r.rawDial(sub, proto, server)
	if e != nil {
		return nil, e
	}
	defer c.Close()
	classify(c, "dns")
	// Cancel losing queries immediately, including already-connected sockets.
	stop := context.AfterFunc(sub, func() { c.Close() })
	defer stop()
	deadline, _ := sub.Deadline()
	if e = c.SetDeadline(deadline); e != nil {
		return nil, e
	}
	ans, _, e := (&dns.Client{Net: proto}).ExchangeWithConnContext(sub, q, &dns.Conn{Conn: c})
	if e != nil {
		return nil, e
	}
	if ans.Truncated {
		return nil, errors.New("truncated DNS response")
	}
	if ans.Rcode != dns.RcodeSuccess && ans.Rcode != dns.RcodeNameError {
		return nil, fmt.Errorf("DNS rcode %d", ans.Rcode)
	}
	return ans, nil
}

func (r *Router) queryServers(ctx context.Context, host string, qtype uint16, servers []string, publicIPv6 bool) (*dns.Msg, error) {
	if len(servers) == 0 {
		return nil, errors.New("no physical DNS servers configured")
	}
	if publicIPv6 {
		return r.queryPublicServers(ctx, host, qtype, servers)
	}
	var last error
	for _, server := range servers {
		for _, proto := range []string{"udp", "tcp"} {
			ans, e := r.exchangeDNS(ctx, host, qtype, server, proto)
			if e == nil {
				return ans, nil
			}
			last = e
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
	}
	return nil, fmt.Errorf("DNS lookup %s: %w", host, last)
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
		result := entry.result
		result.TTL = time.Until(entry.until)
		return result, nil
	}
	type answer struct {
		msg *dns.Msg
		err error
		v6  bool
	}
	ch := make(chan answer, 2)
	for _, t := range []uint16{dns.TypeAAAA, dns.TypeA} {
		go func(t uint16) { m, e := r.query(ctx, host, t); ch <- answer{m, e, t == dns.TypeAAAA} }(t)
	}
	result := Result{TTL: 60 * time.Second}
	var aerr, error6 error
	for i := 0; i < 2; i++ {
		a := <-ch
		if a.err != nil {
			if a.v6 {
				error6 = a.err
			} else {
				aerr = a.err
			}
			continue
		}
		if a.v6 && !hasAAAA(a.msg) {
			for _, rr := range a.msg.Ns {
				if soa, ok := rr.(*dns.SOA); ok {
					result.TTL = min(result.TTL, time.Duration(min(soa.Hdr.Ttl, soa.Minttl))*time.Second)
				}
			}
		}
		for _, rr := range a.msg.Answer {
			ttl := time.Duration(rr.Header().Ttl) * time.Second
			if ttl < result.TTL {
				result.TTL = ttl
			}
			switch x := rr.(type) {
			case *dns.A:
				if a.v6 {
					continue
				}
				result.V4 = append(result.V4, x.A)
			case *dns.AAAA:
				if !a.v6 || x.AAAA.To4() != nil {
					continue
				}
				result.V6 = append(result.V6, x.AAAA)
			}
		}
	}
	// A failed AAAA query is not proof that the destination is IPv4-only.
	if error6 != nil {
		return Result{}, error6
	}
	if len(result.V6) == 0 && r.requireV6(host) {
		return Result{}, errNoV6
	}
	if len(result.V6) == 0 && aerr != nil {
		return Result{}, aerr
	}
	if len(result.V6) == 0 {
		result.TTL = min(result.TTL, negativeWindow)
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
	reason := r.v4Reason(host)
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
