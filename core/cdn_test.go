package v6core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// The same download used two unrelated CNAME chains. Neither scheduler's
// address nor the launcher's signed URL is a permanent fixture.
func TestDownloadDifferentCDNs(t *testing.T) {
	for _, mode := range []string{"default", "encrypted", "no-v6", "failed", "android", "custom"} {
		t.Run(mode, func(t *testing.T) {
			p := Preferences{DoH: mode == "encrypted"}
			host := downloadHost
			if mode == "custom" {
				p.Rules = "files.example ipv6"
				host = "edge.files.example"
			}
			r := New(Config{DNS: []string{"192.0.2.1"}, IPv6DNS: []string{"192.0.2.2"}, Preferences: p, FakeDNS: mode == "android"}, nil)
			defer r.Close()
			var v4, other atomic.Int32
			r.DialOverride = func(ctx context.Context, n, a string) (net.Conn, error) {
				if strings.HasSuffix(a, ":53") {
					c, peer := net.Pipe()
					go func() {
						defer peer.Close()
						dc := &dns.Conn{Conn: peer}
						q, e := dc.ReadMsg()
						if e != nil {
							return
						}
						m := new(dns.Msg).SetReply(q)
						if q.Question[0].Qtype == dns.TypeA {
							rr, _ := dns.NewRR(host + ". 180 IN A 192.0.2.5")
							m.Answer = []dns.RR{rr}
						}
						dc.WriteMsg(m)
					}()
					return c, nil
				}
				if n == "tcp4" || n == "udp4" {
					v4.Add(1)
					return nil, errors.New("unexpected IPv4")
				}
				c, peer := net.Pipe()
				peer.Close()
				return c, nil
			}
			transport := dnsTransport(func(req *http.Request) (*http.Response, error) {
				b, _ := io.ReadAll(req.Body)
				q := new(dns.Msg)
				if e := q.Unpack(b); e != nil {
					return nil, e
				}
				m := new(dns.Msg).SetReply(q)
				rr, _ := dns.NewRR(host + ". 30 IN CNAME no-v6.example.")
				m.Answer = []dns.RR{rr}
				if req.URL.Host == "doh.pub" {
					other.Add(1)
					if mode == "failed" {
						return nil, errors.New("offline")
					}
					if mode != "no-v6" {
						time.Sleep(45 * time.Millisecond)
						m.Answer = nil
						for _, line := range []string{host + ". 25 IN CNAME first.cdn.example.", "first.cdn.example. 10 IN CNAME edge.cdn.example.", "edge.cdn.example. 90 IN AAAA 2001:db8::74", "edge.cdn.example. 90 IN AAAA 2001:db8::75", "unrelated.example. 50 IN AAAA 2001:db8::9"} {
							rr, _ := dns.NewRR(line)
							m.Answer = append(m.Answer, rr)
						}
					}
				}
				wire, e := m.Pack()
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/dns-message"}}, Body: io.NopCloser(bytes.NewReader(wire))}, e
			})
			for _, s := range r.doh {
				s.client.Transport = transport
			}
			ctx := context.Background()
			q := new(dns.Msg)
			q.SetQuestion(host+".", dns.TypeA)
			wire, _ := q.Pack()
			m := new(dns.Msg)
			if err := m.Unpack(r.DNS(ctx, wire)); err != nil {
				t.Fatal(err)
			}
			if mode == "android" {
				if len(m.Answer) != 1 || !isFake(m.Answer[0].(*dns.A).A) {
					t.Fatal(m)
				}
			} else if len(m.Answer) != 0 {
				t.Fatal("real A escaped into client cache", m)
			}
			resolved, err := r.Resolve(ctx, host)
			c, e := r.Dial(ctx, host, "443")
			if c != nil {
				c.Close()
			}
			if mode == "failed" || mode == "no-v6" {
				if err == nil || e == nil {
					t.Fatal("missing AAAA did not fail closed")
				}
				if _, _, e := r.OpenUDP(ctx, host, "443", []byte{1}); e == nil {
					t.Fatal("UDP escaped")
				}
			} else {
				if err != nil || e != nil || len(resolved.V6) != 2 || resolved.TTL > 10*time.Second || r.Flows("")[0].Network != "tcp6" {
					t.Fatal(resolved, err, e)
				}
			}
			if v4.Load() != 0 || other.Load() < 1 || other.Load() > 8 {
				t.Fatal("unexpected IPv4 or missing independent lookup", v4.Load(), other.Load())
			}
		})
	}
}
func TestDownloadPolicyBoundary(t *testing.T) {
	r := New(Config{}, nil)
	defer r.Close()
	if !r.requireV6(strings.ToUpper(downloadHost)+".") || r.requireV6("other."+downloadHost) || r.requireV6(downloadHost+".example") {
		t.Fatal("scope")
	}
	for _, test := range []Config{{AllowIPv4Fallback: true}, {Preferences: Preferences{Other: "dns"}}, {Preferences: Preferences{Rules: downloadHost + " ipv4"}}} {
		c := New(test, nil)
		if c.requireV6(downloadHost) {
			t.Fatal("overrode user preference")
		}
		c.Close()
	}
}
func TestExpiredNegativeAndPositiveReplacement(t *testing.T) {
	r := New(Config{}, nil)
	defer r.Close()
	q := new(dns.Msg)
	q.SetQuestion("cdn.example.", dns.TypeAAAA)
	m := new(dns.Msg).SetReply(q)
	const key = "cdn.example/28"
	_, e := r.cachedQuery(context.Background(), key, func() (*dns.Msg, error) { return m, nil })
	if e != nil || time.Until(r.queryCache[key].until) > negativeWindow {
		t.Fatal(e)
	}
	r.cache["cdn.example"] = cached{Result{V4: []net.IP{net.ParseIP("192.0.2.1")}}, time.Now().Add(time.Minute)}
	rr, _ := dns.NewRR("cdn.example. 30 IN AAAA 2001:db8::9")
	positive := m.Copy()
	positive.Answer = []dns.RR{rr}
	r.rememberAAAA("cdn.example", positive)
	if _, found := r.cache["cdn.example"]; found {
		t.Fatal("fresh AAAA shadowed by IPv4-only cache")
	}
}
func TestKeepApplicationIPv6Destination(t *testing.T) {
	r, calls := fixture(t, Result{V4: []net.IP{net.ParseIP("192.0.2.10")}})
	original := net.ParseIP("2001:db8::74")
	c, err := r.dialTarget(context.Background(), "download.example", "443", original)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if strings.Join(*calls, ",") != "tcp6" {
		t.Fatal("downgraded IPv6 connection", *calls)
	}
	if _, e := r.dialTarget(context.Background(), downloadHost, "443", nil); !errors.Is(e, errNoV6) {
		t.Fatal(e)
	}
}

func TestOrdinaryDomainDoHAlternateIngress(t *testing.T) {
	r := New(Config{Preferences: Preferences{DoH: true}, IPv6DNS: []string{"192.0.2.1"}}, nil)
	defer r.Close()
	var primary, alternate atomic.Int32
	answer := func(second bool) dnsTransport {
		return func(req *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(req.Body)
			q := new(dns.Msg)
			if err := q.Unpack(b); err != nil {
				return nil, err
			}
			a := new(dns.Msg).SetReply(q)
			if second {
				alternate.Add(1)
				rr, _ := dns.NewRR("files.example. 14 IN AAAA 2001:db8::7")
				a.Answer = []dns.RR{rr}
			} else {
				primary.Add(1)
			}
			wire, e := a.Pack()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/dns-message"}}, Body: io.NopCloser(bytes.NewReader(wire))}, e
		}
	}
	for i, s := range r.doh {
		s.client.Transport = answer(i >= 2)
	}
	for range 2 {
		a := r.supplementalAAAA(context.Background(), "files.example")
		m, err := a.msg, a.err
		if err != nil || len(m.Answer) != 1 || m.Answer[0].Header().Ttl != 14 {
			t.Fatal(m, err)
		}
	}
	if primary.Load() != 2 || alternate.Load() != 4 {
		t.Fatal(primary.Load(), alternate.Load())
	}
}

func TestClientNegativeLifetime(t *testing.T) {
	r := New(Config{}, nil)
	defer r.Close()
	q := new(dns.Msg)
	q.SetQuestion("download.example.", dns.TypeAAAA)
	a := new(dns.Msg).SetReply(q)
	soa, _ := dns.NewRR("example. 300 IN SOA ns.example. admin.example. 1 60 60 60 180")
	a.Ns = []dns.RR{soa}
	r.queryCache["download.example/28"] = dnsCached{dnsAnswer: dnsAnswer{msg: a}, stored: time.Now(), until: time.Now().Add(time.Second)}
	w, _ := q.Pack()
	m := new(dns.Msg)
	if err := m.Unpack(r.DNS(context.Background(), w)); err != nil {
		t.Fatal(err)
	}
	if len(m.Ns) != 1 || m.Ns[0].Header().Ttl != 5 || m.Ns[0].(*dns.SOA).Minttl != 5 {
		t.Fatal(m)
	}
	if soa.Header().Ttl != 300 {
		t.Fatal("mutated cached upstream")
	}
}
