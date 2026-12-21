package v6core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// All test origins are arbitrary. A new site must not require any change to
// the resolver or the user's rules.
func mockDoH(r *Router, answer func(context.Context, string, *dns.Msg) (*dns.Msg, error)) {
	for _, source := range r.doh {
		source.client.Transport = dnsTransport(func(req *http.Request) (*http.Response, error) {
			if req.Method != "POST" || req.URL.String() != "https://"+source.provider+"/dns-query" {
				return nil, errors.New("wrong DoH authority")
			}
			wire, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			q := new(dns.Msg)
			if err = q.Unpack(wire); err != nil {
				return nil, err
			}
			m, err := answer(req.Context(), source.server, q)
			if err != nil {
				return nil, err
			}
			data, err := m.Pack()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/dns-message"}}, Body: io.NopCloser(bytes.NewReader(data))}, err
		})
	}
}

func records(q *dns.Msg, lines ...string) *dns.Msg {
	m := new(dns.Msg).SetReply(q)
	for _, line := range lines {
		rr, err := dns.NewRR(line)
		if err != nil {
			panic(err)
		}
		m.Answer = append(m.Answer, rr)
	}
	return m
}

func dnsPipe(answer func(*dns.Msg) *dns.Msg) net.Conn {
	c, p := net.Pipe()
	go func() {
		defer p.Close()
		conn := &dns.Conn{Conn: p}
		q, err := conn.ReadMsg()
		if err == nil {
			if m := answer(q); m != nil {
				_ = conn.WriteMsg(m)
			}
		}
	}()
	return c
}

func encryptedRouter(t *testing.T) *Router {
	t.Helper()
	r := New(Config{Preferences: Preferences{DoH: true}}, nil)
	t.Cleanup(r.Close)
	return r
}

func TestAAAAIndependentIngressAndSharedBudget(t *testing.T) {
	for _, only := range []string{"223.5.5.5", "223.6.6.6", "2400:3200:baba::1", "120.53.53.53"} {
		t.Run(only, func(t *testing.T) {
			r := encryptedRouter(t)
			var hits atomic.Int32
			mockDoH(r, func(ctx context.Context, ip string, q *dns.Msg) (*dns.Msg, error) {
				if ip == only {
					hits.Add(1)
					return records(q, "video.example. 42 IN AAAA 2001:db8::33"), nil
				}
				return records(q), nil
			})
			for range 2 {
				a := r.supplementalAAAA(context.Background(), "VIDEO.Example.")
				if a.err != nil || !hasAAAA(a.msg) || a.msg.Answer[0].Header().Ttl != 30 {
					t.Fatal(a.err, a.msg)
				}
			}
			if hits.Load() != 1 {
				t.Fatal("missed or repeated ingress", hits.Load())
			}
		})
	}
	t.Run("slow_primary", func(t *testing.T) {
		r := encryptedRouter(t)
		var started, stopped atomic.Int32
		mockDoH(r, func(ctx context.Context, ip string, q *dns.Msg) (*dns.Msg, error) {
			if ip != "223.6.6.6" {
				started.Add(1)
				<-ctx.Done()
				stopped.Add(1)
				return nil, ctx.Err()
			}
			select {
			case <-time.After(40 * time.Millisecond):
				return records(q, "slow.example. 18 IN AAAA 2001:db8::48"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
		defer cancel()
		a := r.supplementalAAAA(ctx, "slow.example")
		if a.err != nil || !hasAAAA(a.msg) || started.Load() < 2 {
			t.Fatal(a.err, a.msg, started.Load())
		}
		until := time.Now().Add(time.Second)
		for stopped.Load() != started.Load() && time.Now().Before(until) {
			time.Sleep(time.Millisecond)
		}
		if stopped.Load() != started.Load() {
			t.Fatal("losing requests still running")
		}
	})
}

func TestAAAAFreshAliasRecovery(t *testing.T) {
	for _, mode := range []string{"A", "AAAA", "omitted", "view", "local", "cycle", "invalid", "zero"} {
		t.Run(mode, func(t *testing.T) {
			r := encryptedRouter(t)
			var count, leak atomic.Int32
			mockDoH(r, func(ctx context.Context, ip string, q *dns.Msg) (*dns.Msg, error) {
				count.Add(1)
				name := q.Question[0].Name
				if campusDomain(name) {
					leak.Add(1)
					return nil, errors.New("private name")
				}
				if name == "good.edge.example." {
					return records(q, "GOOD.Edge.EXAMPLE. 120 IN AAAA 2001:db8::c", "unrelated.example. 60 IN AAAA 2001:db8::d"), nil
				}
				if name != "shop.example." {
					return records(q), nil
				}
				if q.Question[0].Qtype == dns.TypeA && (mode == "A" || mode == "omitted") {
					return records(q, "Good.Edge.Example. 70 IN A 192.0.2.5", "mid.example. 7 IN CNAME good.edge.example.", "Shop.Example. 40 IN CNAME MID.example."), nil
				}
				if q.Question[0].Qtype == dns.TypeAAAA && mode == "AAAA" {
					return records(q, "shop.example. 7 IN CNAME good.edge.example."), nil
				}
				if mode == "view" && q.IsEdns0() != nil && len(q.IsEdns0().Option) > 0 {
					subnet := q.IsEdns0().Option[0].(*dns.EDNS0_SUBNET)
					if (subnet.SourceNetmask != 24 || subnet.Family != 2) && (subnet.SourceNetmask != 16 || subnet.Family != 1) {
						return nil, errors.New("unexpected ECS")
					}
					if subnet.Address.Equal(net.ParseIP("2408:8000::")) {
						return records(q, "shop.example. 7 IN CNAME another.example.", "another.example. 90 IN AAAA 2001:db8::c"), nil
					}
				}
				switch mode {
				case "omitted":
					return records(q), nil
				case "local":
					return records(q, "shop.example. 5 IN CNAME portal.BUAA.edu.cn."), nil
				case "cycle":
					return records(q, "shop.example. 30 IN CNAME loop.example.", "loop.example. 30 IN CNAME shop.example."), nil
				case "invalid":
					return records(q, "unrelated.example. 30 IN CNAME good.edge.example.", "shop.example. 30 IN AAAA ::ffff:192.0.2.5", "shop.example. 30 IN AAAA fd00::15", "shop.example. 30 IN AAAA ff02::1", "shop.example. 30 IN AAAA ::", "unrelated.example. 30 IN AAAA 2001:db8::d"), nil
				case "zero":
					return records(q, "shop.example. 0 IN CNAME good.edge.example."), nil
				}
				return records(q, "shop.example. 500 IN CNAME missing.example."), nil
			})
			a := r.supplementalAAAA(context.Background(), "shop.example")
			if count.Load() > int32(len(r.doh)+maxAliases+8+3) || leak.Load() > 0 {
				t.Fatal(count.Load(), leak.Load())
			}
			if mode == "A" || mode == "AAAA" || mode == "view" || mode == "omitted" {
				if a.err != nil || !hasAAAA(a.msg) || len(a.msg.Answer) != 1 {
					t.Fatal(a.err, a.msg)
				}
				v := a.msg.Answer[0].(*dns.AAAA)
				if v.Hdr.Name != "shop.example." || v.Hdr.Ttl > 7 || v.AAAA.String() != "2001:db8::c" {
					t.Fatal("incorrect owner, TTL or address", v)
				}
			} else if hasAAAA(a.msg) {
				t.Fatal("accepted untrusted origin", a.msg)
			}
		})
	}
}
func TestAAAANetworkResolversAndPublicBoundary(t *testing.T) {
	for _, site := range []string{"files.example", "WIFI.BUAA.EDU.CN.", "host.local.", "home.arpa", "localhost", "x.internal", "NAS.LAN."} {
		t.Run(site, func(t *testing.T) {
			r := New(Config{DNS: []string{"192.0.2.1", "192.0.2.2"}, Preferences: Preferences{DoH: true}}, nil)
			defer r.Close()
			var second, public atomic.Int32
			mockDoH(r, func(_ context.Context, _ string, q *dns.Msg) (*dns.Msg, error) { public.Add(1); return records(q), nil })
			r.DialOverride = func(_ context.Context, proto, server string) (net.Conn, error) {
				return dnsPipe(func(q *dns.Msg) *dns.Msg {
					if server == "192.0.2.2:53" {
						second.Add(1)
						return records(q, q.Question[0].Name+" 60 IN AAAA 2001:db8::5")
					}
					return records(q)
				}), nil
			}
			a, err := r.query(context.Background(), site, dns.TypeAAAA)
			if err != nil || hasAAAA(a) != (site == "files.example") || public.Load() > 0 || second.Load() > 1 {
				t.Fatal(a, err, public.Load(), second.Load())
			}
		})
	}
}

func TestAAAAQuestionAndChainValidation(t *testing.T) {
	q := new(dns.Msg)
	q.SetQuestion("www.example.", dns.TypeAAAA)
	for _, mutate := range []func(*dns.Msg){
		func(m *dns.Msg) { m.Truncated = true },
		func(m *dns.Msg) { m.Id++ },
		func(m *dns.Msg) { m.Question[0].Qtype = dns.TypeA },
		func(m *dns.Msg) { m.Question[0].Name = "not.example." },
		func(m *dns.Msg) { m.Response = false },
		func(m *dns.Msg) { m.Rcode = dns.RcodeServerFailure },
		func(m *dns.Msg) { m.Question = nil },
	} {
		m := records(q)
		mutate(m)
		if validateReply(q, m) == nil {
			t.Fatal("accepted invalid DNS response", m)
		}
	}
	m := records(q, "www.example. 50 IN CNAME cdn.example.", "www.example. 60 IN CNAME other.example.", "cdn.example. 20 IN AAAA 2001:db8::7")
	if hasAAAA(m) {
		t.Fatal("conflicting aliases accepted")
	}
	m = records(q, "www.example. 50 IN CNAME a.example.", "a.example. 60 IN CNAME b.example.", "b.example. 30 IN CNAME a.example.")
	if _, e := readPath("www.example", m, dns.TypeAAAA, true); e == nil {
		t.Fatal("alias cycle accepted")
	}
}

func TestAAAACanceledOwnerDoesNotPoisonWaiters(t *testing.T) {
	r := encryptedRouter(t)
	owner, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	go r.cachedQuery(owner, "host.example/28", func() (*dns.Msg, error) {
		close(entered)
		<-owner.Done()
		return nil, owner.Err()
	})
	<-entered
	var calls atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, err := r.cachedQuery(context.Background(), "host.example/28", func() (*dns.Msg, error) {
				calls.Add(1)
				q := new(dns.Msg)
				q.SetQuestion("host.example.", dns.TypeAAAA)
				return records(q, "host.example. 30 IN AAAA 2001:db8::8"), nil
			})
			if err != nil || !hasAAAA(m) {
				t.Error(m, err)
			}
		}()
	}
	cancel()
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal("coalescing failed", calls.Load())
	}
}

// Simulate expiry without sleeping or changing the machine clock. The next
// lookup runs a real DNS round. The independent recent IPv6 guard survives.
func expireAddresses(r *Router, name string) {
	r.queryMu.Lock()
	delete(r.queryCache, name+"/28")
	delete(r.queryCache, "public/"+name)
	r.queryMu.Unlock()
	r.mu.Lock()
	delete(r.cache, name)
	r.mu.Unlock()
}

func TestAAAALearnedAliasRespectsBothExpirations(t *testing.T) {
	r := encryptedRouter(t)
	const host = "unexpected-new-name.example"
	var stage, terminals atomic.Int32
	mockDoH(r, func(ctx context.Context, ip string, q *dns.Msg) (*dns.Msg, error) {
		if q.Question[0].Name == "observed.edge.example." {
			terminals.Add(1)
			return records(q, "observed.edge.example. 300 IN AAAA 2001:db8::2"), nil
		}
		if stage.Load() == 0 {
			return records(q, host+". 40 IN CNAME observed.edge.example.", "observed.edge.example. 1 IN AAAA 2001:db8::1"), nil
		}
		return records(q), nil
	})
	a, err := r.Resolve(context.Background(), host)
	if err != nil || len(a.V6) != 1 || a.TTL > time.Second {
		t.Fatal(a, err)
	}
	stage.Store(1)
	expireAddresses(r, host)
	b, err := r.Resolve(context.Background(), host)
	if err != nil || len(b.V6) != 1 || b.V6[0].String() != "2001:db8::2" || b.TTL > 30*time.Second || terminals.Load() != 1 {
		t.Fatal("did not refresh the live CNAME", b, err, terminals.Load())
	}
	expireAddresses(r, host)
	r.mu.Lock()
	seen := r.recentV6[host]
	seen.alias.aliasUntil = time.Now().Add(-time.Second)
	r.recentV6[host] = seen
	r.mu.Unlock()
	if c, err := r.Resolve(context.Background(), host); !errors.Is(err, errNoV6) || len(c.V6) != 0 || terminals.Load() != 1 {
		t.Fatal("expired CNAME was reused", c, err, terminals.Load())
	}
}

func TestAAAAGuardAfterPositive(t *testing.T) {
	for _, mode := range []string{"strict", "fallback", "ipv4", "ipv6", "dns", "inherit"} {
		t.Run(mode, func(t *testing.T) {
			const host = "fresh.example"
			p := Preferences{}
			switch mode {
			case "dns":
				p.Other = "dns"
			case "inherit":
			default:
				p.Rules = host + " " + mode
			}
			r := New(Config{DNS: []string{"192.0.2.53"}, Preferences: p}, nil)
			defer r.Close()
			var missing atomic.Bool
			var v4, v6 atomic.Int32
			r.DialOverride = func(ctx context.Context, n, a string) (net.Conn, error) {
				if a == "192.0.2.53:53" {
					return dnsPipe(func(q *dns.Msg) *dns.Msg {
						if q.Question[0].Qtype == dns.TypeA {
							return records(q, host+". 60 IN A 192.0.2.8")
						}
						if missing.Load() {
							return records(q)
						}
						return records(q, host+". 33 IN AAAA 2001:db8::9")
					}), nil
				}
				if n == "tcp4" || n == "udp4" {
					v4.Add(1)
				} else {
					v6.Add(1)
				}
				c, p := net.Pipe()
				p.Close()
				return c, nil
			}
			ctx := context.Background()
			first, err := r.Resolve(ctx, host)
			if err != nil || (len(first.V6) > 0) != (mode != "ipv4") {
				t.Fatal(first, err)
			}
			missing.Store(true)
			expireAddresses(r, host)
			if mode == "dns" || mode == "fallback" || mode == "ipv4" {
				c, err := r.Dial(ctx, host, "443")
				if err != nil || v4.Load() != 1 {
					t.Fatal(err, v4.Load())
				}
				c.Close()
				return
			}
			for _, target := range []string{host, "Fresh.Example.", "192.0.2.8"} {
				if c, err := r.Dial(ctx, target, "443"); c != nil || !errors.Is(err, errNoV6) {
					t.Fatal(target, c, err)
				}
				if _, _, err := r.OpenUDP(ctx, target, "443", []byte{1}); !errors.Is(err, errNoV6) {
					t.Fatal(target, err)
				}
			}
			q := new(dns.Msg)
			q.SetQuestion(host+".", dns.TypeA)
			wire, _ := q.Pack()
			m := new(dns.Msg)
			if m.Unpack(r.DNS(ctx, wire)) != nil || len(m.Answer) > 0 || v4.Load()+v6.Load() != 0 {
				t.Fatal("address leaked or stale address reused", m)
			}
			r.mu.Lock()
			delete(r.recentV6, host)
			r.mu.Unlock()
			if r.requireV6(host) != (mode == "ipv6") {
				t.Fatal("guard expiry overrode policy")
			}
		})
	}
}

func TestAAAAConflictAndPartialAreNotCleanNegatives(t *testing.T) {
	for _, tc := range []struct {
		name, mode, status, reason string
		blocked, partial           bool
	}{
		{"clean", "strict", "no_aaaa", "no_aaaa", false, false},
		{"partial", "strict", "dns_partial", "dns_partial", false, true},
		{"conflict", "strict", "dns_conflict", "", true, false},
		{"conflict", "fallback", "dns_conflict", "dns_conflict", false, false},
		{"conflict", "dns", "dns_conflict", "dns_conflict", false, false},
		{"clean", "ipv6", "no_aaaa", "", true, false},
	} {
		t.Run(tc.name+"_"+tc.mode, func(t *testing.T) {
			const host = "different.example"
			p := Preferences{DoH: true, Rules: host + " " + tc.mode}
			if tc.mode == "dns" {
				p = Preferences{Other: "dns", DoH: true}
			}
			r := New(Config{DNS: []string{"192.0.2.53"}, Preferences: p}, nil)
			defer r.Close()
			var dials atomic.Int32
			r.DialOverride = func(ctx context.Context, n, a string) (net.Conn, error) {
				if a == "192.0.2.53:53" {
					return dnsPipe(func(q *dns.Msg) *dns.Msg {
						if q.Question[0].Qtype == dns.TypeA {
							return records(q, host+". 180 IN A 192.0.2.8")
						}
						return records(q, host+". 300 IN CNAME a.cdn.example.")
					}), nil
				}
				dials.Add(1)
				c, p := net.Pipe()
				go func() {
					defer p.Close()
					b := make([]byte, 4096)
					p.Read(b)
					io.WriteString(p, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
				}()
				return c, nil
			}
			mockDoH(r, func(ctx context.Context, ip string, q *dns.Msg) (*dns.Msg, error) {
				if tc.partial && ip == "223.6.6.6" {
					return nil, errors.New("unreachable")
				}
				if tc.name == "conflict" && ip == "223.5.5.5" && q.Question[0].Name == host+"." {
					return records(q, host+". 60 IN CNAME b.cdn.example."), nil
				}
				return records(q), nil
			})
			out, err := r.Probe(context.Background(), "http://"+host+"/", "HEAD")
			if (err != nil) != tc.blocked || out["dns_status"] != tc.status || out["dns_partial"] != tc.partial || out["dns_cache"] != "miss" {
				t.Fatal(out, err)
			}
			if tc.blocked {
				if dials.Load() != 0 {
					t.Fatal("blocked origin dialed")
				}
				if tc.name == "conflict" {
					q := new(dns.Msg)
					q.SetQuestion(host+".", dns.TypeA)
					wire, _ := q.Pack()
					m := new(dns.Msg)
					if e := m.Unpack(r.DNS(context.Background(), wire)); e != nil || len(m.Answer) != 0 || m.Rcode != dns.RcodeServerFailure {
						t.Fatal("conflicting response seeded IPv4 cache", m, e)
					}
					if _, _, e := r.OpenUDP(context.Background(), host, "443", []byte{0}); !errors.Is(e, errConflictingDNS) {
						t.Fatal(e)
					}
				}
			} else {
				if got := r.Flows(host); len(got) != 1 || got[0].Reason != tc.reason {
					t.Fatal(got)
				}
				out, err = r.Probe(context.Background(), "http://"+host+"/", "HEAD")
				if err != nil || out["dns_cache"] != "hit" || out["dns_status"] != tc.status || len(out["dns_attempts"].([]dnsAttempt)) != 0 {
					t.Fatal(out, err)
				}
			}
		})
	}
}

func TestAAAAFreshDiscoveryOnlyChangesSubsequentFlows(t *testing.T) {
	const name = "download.example"
	r := New(Config{DNS: []string{"192.0.2.1"}}, nil)
	defer r.Close()
	var found atomic.Bool
	r.DialOverride = func(ctx context.Context, n, a string) (net.Conn, error) {
		if a == "192.0.2.1:53" {
			return dnsPipe(func(q *dns.Msg) *dns.Msg {
				if q.Question[0].Qtype == dns.TypeA {
					return records(q, name+". 120 IN A 192.0.2.9")
				}
				if found.Load() {
					return records(q, name+". 30 IN AAAA 2001:db8::15")
				}
				return records(q)
			}), nil
		}
		c, p := net.Pipe()
		go func() { defer p.Close(); io.Copy(p, p) }()
		return c, nil
	}
	ctx := context.Background()
	first, err := r.Dial(ctx, name, "443")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	found.Store(true)
	r.queryMu.Lock()
	delete(r.queryCache, name+"/28")
	r.queryMu.Unlock()
	q := new(dns.Msg)
	q.SetQuestion("DOWNLOAD.example.", dns.TypeAAAA)
	wire, _ := q.Pack()
	m := new(dns.Msg)
	if m.Unpack(r.DNS(ctx, wire)) != nil || !hasAAAA(m) || m.Question[0] != q.Question[0] {
		t.Fatal(m)
	}
	second, err := r.Dial(ctx, name, "443")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if flows := r.Flows(name); len(flows) != 2 || flows[0].Network != "tcp4" || flows[1].Network != "tcp6" {
		t.Fatal(flows)
	}
	first.SetDeadline(time.Now().Add(time.Second))
	if _, err := first.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 1)
	if _, err := io.ReadFull(first, b); err != nil || b[0] != 'x' {
		t.Fatal("previous flow interrupted", err)
	}
}

func TestAAAACustomResolverCNAMEWithoutSOA(t *testing.T) {
	for _, supplement := range []bool{false, true} {
		cfg := Config{DNS: []string{"192.0.2.53"}}
		if supplement {
			cfg.IPv6DNS = []string{"192.0.2.54"}
		}
		r := New(cfg, nil)
		var leaked atomic.Bool
		r.DialOverride = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "192.0.2.53:53" && addr != "192.0.2.54:53" {
				leaked.Store(true)
				return nil, errors.New("outside custom list")
			}
			return dnsPipe(func(q *dns.Msg) *dns.Msg {
				if q.IsEdns0() != nil && len(q.IsEdns0().Option) > 0 {
					leaked.Store(true)
				}
				if supplement && addr == "192.0.2.53:53" {
					return records(q)
				}
				if q.Question[0].Name == "asset.example." {
					return records(q, "asset.example. 12 IN CNAME custom.edge.example.")
				}
				return records(q, "custom.edge.example. 120 IN AAAA 2001:db8::11")
			}), nil
		}
		a, err := r.query(context.Background(), "asset.example", dns.TypeAAAA)
		if err != nil || !hasAAAA(a) || leaked.Load() {
			t.Fatal(a, err, leaked.Load())
		}
		path, err := readPath("asset.example", a, dns.TypeAAAA, false)
		if err != nil || len(path.ips) != 1 || path.ttl > 12 {
			t.Fatal(path, err)
		}
		r.Close()
	}
}

func TestAAAAQueryLoadBound(t *testing.T) {
	r := encryptedRouter(t)
	var inFlight, peak atomic.Int32
	mockDoH(r, func(ctx context.Context, ip string, q *dns.Msg) (*dns.Msg, error) {
		active := inFlight.Add(1)
		defer inFlight.Add(-1)
		for n := peak.Load(); n < active; n = peak.Load() {
			if peak.CompareAndSwap(n, active) {
				break
			}
		}
		if ip == "2400:3200::1" && q.Question[0].Qtype == dns.TypeAAAA {
			return records(q, q.Question[0].Name+" 12 IN CNAME other.example."), nil
		}
		select {
		case <-time.After(7 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return records(q), nil
	})
	var wg sync.WaitGroup
	for _, site := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := r.supplementalAAAA(context.Background(), site+".example")
			if a.err != nil {
				t.Error(a.err)
			}
		}()
	}
	wg.Wait()
	if n := peak.Load(); n > int32(cap(r.publicSlots)) || n == 0 || inFlight.Load() != 0 {
		t.Fatal("unbounded or leaked queries", n, inFlight.Load())
	}
}

func TestAAAANegativeAliasAgeAcrossCaches(t *testing.T) {
	r := New(Config{}, nil)
	defer r.Close()
	q := new(dns.Msg)
	q.SetQuestion("negative.example.", dns.TypeAAAA)
	empty := records(q, "negative.example. 300 IN CNAME old.cdn.example.")
	soa, _ := dns.NewRR("example. 300 IN SOA ns.example. admin.example. 1 60 60 60 180")
	empty.Ns = []dns.RR{soa}
	first := time.Now().Add(-4 * time.Second)
	r.queryCache["negative.example/28"] = dnsCached{
		dnsAnswer: dnsAnswer{msg: empty, expires: first.Add(negativeWindow)},
		stored:    first, until: first.Add(negativeWindow),
	}
	a := r.queryRecords(context.Background(), "negative.example", dns.TypeAAAA)
	if a.err != nil || a.msg.Answer[0].Header().Ttl > 1 || a.msg.Ns[0].Header().Ttl > 1 || a.msg.Ns[0].(*dns.SOA).Minttl > 1 || a.lifetime() > time.Second {
		t.Fatal("negative lifetime was reset", a.msg, a.err, a.lifetime())
	}
	if empty.Answer[0].Header().Ttl != 300 || empty.Ns[0].(*dns.SOA).Minttl != 180 {
		t.Fatal("mutated cache")
	}
}

// All five UDP workers and the next three TCP workers used to wait out the
// same deadline, starving encrypted recovery even with a known CDN chain.
func TestAAAAStalledPlainSourcesLeaveTimeForHTTPS(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		r := New(Config{DNS: []string{"192.0.2.1"}, IPv6DNS: []string{"2400:3200::1", "2400:3200:baba::1", "223.5.5.5", "223.6.6.6"}}, nil)
		var invalid atomic.Bool
		r.DialOverride = func(ctx context.Context, n, a string) (net.Conn, error) {
			if a == "192.0.2.1:53" {
				return dnsPipe(func(q *dns.Msg) *dns.Msg {
					if delayed {
						time.Sleep(135 * time.Millisecond)
					}
					if q.Question[0].Name == "network-only.example." {
						return records(q)
					}
					return records(q, "cdn.example. 120 IN CNAME network-only.example.")
				}), nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		mockDoH(r, func(ctx context.Context, ip string, q *dns.Msg) (*dns.Msg, error) {
			if q.Question[0].Name != "cdn.example." {
				invalid.Store(true)
			}
			if ip == "2400:3200::1" && q.Question[0].Qtype == dns.TypeAAAA {
				return records(q, "cdn.example. 30 IN AAAA 2001:db8::3"), nil
			}
			return records(q), nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 1100*time.Millisecond)
		start := time.Now()
		a, err := r.query(ctx, "cdn.example", dns.TypeAAAA)
		elapsed := time.Since(start)
		cancel()
		r.Close()
		if err != nil || !hasAAAA(a) || invalid.Load() || elapsed > 950*time.Millisecond {
			t.Fatal("recovery delayed or leaked local target", delayed, err, a, elapsed)
		}
	}
}

func TestAAAADualStackDoesNotWaitForFirstResolverTimeout(t *testing.T) {
	r := New(Config{DNS: []string{"192.0.2.1", "192.0.2.2"}}, nil)
	defer r.Close()
	r.DialOverride = func(ctx context.Context, n, addr string) (net.Conn, error) {
		if addr == "192.0.2.1:53" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return dnsPipe(func(q *dns.Msg) *dns.Msg {
			if q.Question[0].Qtype == dns.TypeA {
				return records(q, "target.example. 60 IN A 192.0.2.5")
			}
			return records(q, "target.example. 60 IN AAAA 2001:db8::a")
		}), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	answer, err := r.Resolve(ctx, "target.example")
	if err != nil || len(answer.V4) != 1 || len(answer.V6) != 1 {
		t.Fatal(answer, err)
	}
}

func TestAAAAConflictingCDNsRecoverThroughAlternateAChain(t *testing.T) {
	r := encryptedRouter(t)
	mockDoH(r, func(_ context.Context, ip string, q *dns.Msg) (*dns.Msg, error) {
		if q.Question[0].Name == "actual.edge.example." {
			return records(q, "actual.edge.example. 30 IN AAAA 2001:db8::21"), nil
		}
		if q.Question[0].Name != "media.example." {
			return records(q), nil
		}
		if q.Question[0].Qtype == dns.TypeA && len(q.IsEdns0().Option) > 0 {
			return records(q, "media.example. 15 IN CNAME actual.edge.example.", "actual.edge.example. 90 IN A 192.0.2.30"), nil
		}
		if ip == "1.12.12.12" {
			return records(q, "media.example. 90 IN CNAME one.edge.example."), nil
		}
		return records(q, "media.example. 90 IN CNAME two.edge.example."), nil
	})
	a, err := r.Resolve(context.Background(), "media.example")
	if err != nil || len(a.V4) != 0 || len(a.V6) != 1 || a.V6[0].String() != "2001:db8::21" || a.TTL > 15*time.Second {
		t.Fatal("did not recover verified AAAA from the A alias", a, err)
	}
}

// A long-lived HTTP/2 session may keep returning the same negative chain.
// Serve AAAA only on a new session; the initial connection must remain usable.
func TestAAAAConflictRetriesOnIndependentSession(t *testing.T) {
	var mu sync.Mutex
	var first string
	var fresh int
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, err := io.ReadAll(req.Body)
		q := new(dns.Msg)
		if err != nil || q.Unpack(b) != nil || req.ProtoMajor != 2 {
			t.Error("bad HTTPS query", err, req.ProtoMajor)
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		if first == "" {
			first = req.RemoteAddr
		}
		other := first != req.RemoteAddr
		if other {
			fresh++
		}
		mu.Unlock()
		m := records(q)
		if q.Question[0].Name == "any.example." {
			if other && q.Question[0].Qtype == dns.TypeAAAA {
				m = records(q, "any.example. 12 IN AAAA 2001:db8::91")
			} else {
				m = records(q, "any.example. 20 IN CNAME first.example.")
			}
		}
		data, err := m.Pack()
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		w.Write(data)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	r := encryptedRouter(t)
	mockDoH(r, func(_ context.Context, _ string, q *dns.Msg) (*dns.Msg, error) {
		if q.Question[0].Name == "any.example." {
			return records(q, "any.example. 20 IN CNAME second.example."), nil
		}
		return records(q), nil
	})
	source := &r.doh[2]
	source.provider = srv.Listener.Addr().String()
	source.client = srv.Client()
	primary := func() {
		q := upstreamQuestion("any.example", dns.TypeAAAA, nil)
		if a, err := source.queryHTTPS(context.Background(), q, false); err != nil || hasAAAA(a) {
			t.Fatal("shared connection was lost", a, err)
		}
	}
	primary()
	trace := &dnsTrace{}
	a := r.supplementalAAAA(context.WithValue(context.Background(), dnsTraceKey{}, trace), "any.example")
	if a.err != nil || !hasAAAA(a.msg) {
		t.Fatal("failed to recheck on a new connection", a.msg, a.err)
	}
	primary()
	mu.Lock()
	defer mu.Unlock()
	if fresh != 1 {
		t.Fatal("unexpected number of isolated queries", fresh)
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	var retry int
	for _, d := range trace.attempts {
		if d.Purpose == "recheck" {
			retry++
		}
	}
	if retry < 1 || retry > 4 || len(trace.attempts) > 28 {
		t.Fatal("exceeded conflict budget", retry, len(trace.attempts))
	}
}

func TestAAAAPhysicalAliasOnlyInAAnswer(t *testing.T) {
	for _, public := range []bool{false, true} {
		r := New(Config{DNS: []string{"192.0.2.53"}, Preferences: Preferences{DoH: public}}, nil)
		var leaked atomic.Bool
		var follows atomic.Int32
		mockDoH(r, func(_ context.Context, _ string, q *dns.Msg) (*dns.Msg, error) {
			if !public || q.Question[0].Name != "assets.example." {
				leaked.Store(true)
			}
			return records(q), nil
		})
		r.DialOverride = func(_ context.Context, n, server string) (net.Conn, error) {
			if server != "192.0.2.53:53" {
				leaked.Store(true)
			}
			return dnsPipe(func(q *dns.Msg) *dns.Msg {
				if q.Question[0].Qtype == dns.TypeA {
					return records(q, "assets.example. 6 IN CNAME split.edge.example.", "split.edge.example. 60 IN A 192.0.2.11")
				}
				if q.Question[0].Name == "split.edge.example." {
					follows.Add(1)
					return records(q, "split.edge.example. 60 IN AAAA 2001:db8::19")
				}
				return records(q)
			}), nil
		}
		got, err := r.query(context.Background(), "assets.example", dns.TypeAAAA)
		if err != nil || !hasAAAA(got) || len(got.Answer) != 1 || got.Answer[0].Header().Ttl > 6 {
			t.Fatal("physical alias was not used", public, got, err)
		}
		result, err := r.Resolve(context.Background(), "assets.example")
		if err != nil || len(result.V4) != 1 || len(result.V6) != 1 || follows.Load() != 1 || leaked.Load() {
			t.Fatal("invalid scope or repeated follow-up", result, err, follows.Load(), leaked.Load())
		}
		r.Close()
	}
}
