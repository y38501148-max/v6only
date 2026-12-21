package v6core

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestTrafficUpgradeExactRollups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.sqlite")
	db, err := sql.Open(trafficDriver, trafficDSN(path, true))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.December, 12, 10, 3, 17, 0, time.FixedZone("test", 19800))
	d := time.Date(2026, time.December, 12, 0, 0, 0, 0, now.Location()).Unix()
	_, err = db.Exec(`CREATE TABLE traffic(at INTEGER PRIMARY KEY,v4_up INTEGER,v4_down INTEGER,v6_up INTEGER,v6_down INTEGER);
 CREATE TABLE meta(key TEXT PRIMARY KEY,value INTEGER);
 INSERT INTO meta VALUES('started_at',1);`)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []int64{d - 1, d, d + 59, d + 62, d + 3599, d + 3600, d + 8080} {
		if _, err = db.Exec("INSERT INTO traffic VALUES(?,1,2,3,4)", at); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := OpenTraffic(path)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.pending[d+62] = Bytes{10, 0, 0, 1}
	s.reasons[reasonKey{d + 60, "rule_ipv4"}] = 10
	s.mu.Unlock()
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenTraffic(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, v := range []struct{ lo, hi, up, down int64 }{{0, d + 8080, 16, 25}, {d + 1, d + 8080, 14, 17}, {d + 59, d + 63, 12, 9}, {d + 60, d + 3600, 12, 9}, {d, d + 8081, 16, 25}} {
		r, e := s.Report(v.lo, v.hi)
		if e != nil || r.V4Up != v.up || r.V6Down != v.down || r.StartedAt != 1 {
			t.Fatalf("%+v got %+v %v", v, r, e)
		}
	}
	m, e := ReadSummary(path, now)
	if e != nil || m.Month != 31 || m.Today != 28 || m.Reasons["unknown"] != 21 || m.Reasons["rule_ipv4"] != 10 || m.V4Up != 17 {
		t.Fatal(m, e)
	}
}

func TestDomainPoliciesAndTuning(t *testing.T) {
	p := Preferences{Campus: "strict", Other: "dns", Mobile: "fallback", Rules: "Example.org fallback\ncdn.example.org strict\nplay.example.org ipv4"}
	path := filepath.Join(t.TempDir(), "preferences.json")
	if err := p.Save(path); err != nil {
		t.Fatal(err)
	}
	q, e := LoadPreferences(path)
	if e != nil || q != p {
		t.Fatal(q, e)
	}
	for _, bad := range []string{"example.org unknown", "a.b ipv4\nA.B strict", "a.b.c..d ipv4", "a;b.test ipv4", "1.2.3.4 ipv4"} {
		if (Preferences{Rules: bad}).Save(path) == nil {
			t.Fatal(bad)
		}
	}
	r := New(Config{Preferences: p, Profile: "campus", AllowIPv4Fallback: true}, nil)
	defer r.Close()
	if r.Fallback() || r.canFallback("evil-example.org") || !r.canFallback("a.example.org") || r.canFallback("www.cdn.example.org.") || r.rule("PLAY.example.org.") != "ipv4" {
		t.Fatal("domain scope")
	}
	r2 := New(Config{Preferences: p, Profile: "other", FakeDNS: true, ChatGPTIPv4: true}, nil)
	defer r2.Close()
	if !r2.Light() || r2.cfg.FakeDNS || r2.cfg.ChatGPTIPv4 || len(r2.rules) > 0 {
		t.Fatal("DNS-only mode applied forwarding policy")
	}
	data, e := os.ReadFile("../updates/tuning-v1.json")
	if e != nil {
		t.Fatal(e)
	}
	v, e := verifyTuning(data)
	if e != nil || v.Revision < 1 {
		t.Fatal(v, e)
	}
	if _, err := verifyTuning([]byte(strings.Replace(string(data), "stagger_ms", "stagger_mx", 1))); err == nil {
		t.Fatal("accepted changed tuning")
	}
}

func TestImmediateAAAACachedTTLAndStrictDial(t *testing.T) {
	l, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := &dns.Server{PacketConn: l, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		if q.Question[0].Qtype == dns.TypeA {
			calls.Add(1)
			return
		}
		rr, _ := dns.NewRR("fast.test. 20 IN AAAA 2001:db8::1")
		m := new(dns.Msg).SetReply(q)
		m.Answer = []dns.RR{rr}
		w.WriteMsg(m)
	})}
	go server.ActivateAndServe()
	defer server.Shutdown()
	r := New(Config{DNS: []string{l.LocalAddr().String()}}, nil)
	defer r.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	q := new(dns.Msg)
	q.SetQuestion("fast.test.", dns.TypeAAAA)
	wire, _ := q.Pack()
	m := new(dns.Msg)
	if e := m.Unpack(r.DNS(ctx, wire)); e != nil || len(m.Answer) != 1 {
		t.Fatal(m, e)
	}
	r.queryMu.Lock()
	v := r.queryCache["fast.test/28"]
	v.stored = v.stored.Add(-4 * time.Second)
	r.queryCache["fast.test/28"] = v
	r.queryMu.Unlock()
	if e := m.Unpack(r.DNS(ctx, wire)); e != nil || m.Answer[0].Header().Ttl != 16 {
		t.Fatal(m, e)
	}
	r.DialOverride = func(_ context.Context, n, a string) (net.Conn, error) {
		if n != "tcp6" {
			return nil, errors.New("unexpected IPv4 dial")
		}
		c, p := net.Pipe()
		p.Close()
		return c, nil
	}
	c, e := r.Dial(ctx, "fast.test", "443")
	if e != nil {
		t.Fatal(e)
	}
	c.Close()
	if calls.Load() != 0 {
		t.Fatal("waited for A")
	}
}

type dnsTransport func(*http.Request) (*http.Response, error)

func (f dnsTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
func TestDoHBoundaries(t *testing.T) {
	r := New(Config{Preferences: Preferences{DoH: true}, IPv6DNS: []string{"192.0.2.53"}}, nil)
	defer r.Close()
	var calls atomic.Int32
	transport := dnsTransport(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		if req.Method != "POST" || (req.URL.String() != "https://dns.alidns.com/dns-query" && req.URL.String() != "https://doh.pub/dns-query") {
			t.Fatal(req)
		}
		b, _ := io.ReadAll(req.Body)
		q := new(dns.Msg)
		if e := q.Unpack(b); e != nil {
			t.Fatal(e)
		}
		a := new(dns.Msg).SetReply(q)
		if q.Question[0].Name == "bad.test." {
			a.Question[0].Name = "wrong.test."
		}
		rr, _ := dns.NewRR("ok.test. 10 IN AAAA 2001:db8::3")
		a.Answer = []dns.RR{rr}
		wire, _ := a.Pack()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/dns-message"}}, Body: io.NopCloser(strings.NewReader(string(wire)))}, nil
	})
	for _, s := range r.doh {
		s.client.Transport = transport
	}
	if _, e := r.query(context.Background(), "gw.buaa.edu.cn", dns.TypeAAAA); e == nil || calls.Load() != 0 {
		t.Fatal("campus name sent to public DNS")
	}
	if _, e := r.query(context.Background(), "ok.test", dns.TypeAAAA); e != nil {
		t.Fatal(e)
	}
	if _, e := r.query(context.Background(), "bad.test", dns.TypeAAAA); e == nil {
		t.Fatal("mismatched DoH question accepted")
	}
}
func TestAdaptiveAttemptBudget(t *testing.T) {
	var calls atomic.Int32
	r := New(Config{}, func(string, string, syscall.RawConn) error { calls.Add(1); return errors.New("fixture") })
	defer r.Close()
	ips := []net.IP{net.ParseIP("2001:db8::1"), net.ParseIP("2001:db8::2"), net.ParseIP("2001:db8::3"), net.ParseIP("2001:db8::4")}
	_, _ = r.dialIPv6(context.Background(), "public.test", "443", ips)
	if calls.Swap(0) != 8 {
		t.Error("budget must include additional addresses")
	}
	r.fast.Store(8)
	_, _ = r.dialIPv6(context.Background(), "public.test", "443", ips[:1])
	if calls.Load() != 2 || r.fast.Load() != 0 {
		t.Fatal("adaptation failed")
	}
}
