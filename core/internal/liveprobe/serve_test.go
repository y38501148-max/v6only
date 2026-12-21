package liveprobe

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/miekg/dns"
	core "github.com/y38501148-max/v6only/core"
)

func endpoint(t *testing.T) string {
	t.Helper()
	// Darwin limits UNIX socket paths to 104 bytes.
	dir, err := os.MkdirTemp("", "v6p")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "traffic.sqlite")
}

func TestAAAALiveProbeAndForwardingShareDNS(t *testing.T) {
	addr := endpoint(t)
	if _, ok := Try(addr, "unused.example"); ok {
		t.Fatal("unstarted core claimed an origin")
	}
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	var hits, queries atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		if req.Method != method || req.URL.Path != "/sample" {
			t.Error(req.Method, req.URL.Path)
		}
		w.WriteHeader(204)
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()
	packet, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dnsServer := &dns.Server{PacketConn: packet, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		queries.Add(1)
		m := new(dns.Msg).SetReply(q)
		if q.Question[0].Qtype == dns.TypeAAAA {
			rr, _ := dns.NewRR("asset.example. 60 IN AAAA ::1")
			m.Answer = []dns.RR{rr}
		}
		w.WriteMsg(m)
	})}
	go dnsServer.ActivateAndServe()
	defer dnsServer.Shutdown()
	router := core.New(core.Config{DNS: []string{packet.LocalAddr().String()}}, nil)
	defer router.Close()
	stop, err := Serve(addr, router.Probe)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	url := "http://asset.example:" + port + "/sample"
	for _, cache := range []string{"miss", "hit"} {
		result, ok := Try(addr, url)
		if !ok || result["dns_cache"] != cache || result["dns_status"] != "ipv6" || result["http_status"] != float64(204) || result["error"] != "" {
			t.Fatal(ok, result)
		}
	}
	c, err := router.Dial(context.Background(), "asset.example", port)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if hits.Load() != 2 || queries.Load() != 2 || len(router.Flows("asset.example")) != 3 {
		t.Fatal(hits.Load(), queries.Load(), router.Flows(""))
	}
	if result, ok := Try(addr, "ftp://asset.example"); !ok || result["error"] == "" || hits.Load() != 2 {
		t.Fatal("failed probe was retried or invalid URL accepted", result)
	}
}

func TestAAAALiveProbeNoDuplicateOnDisconnect(t *testing.T) {
	addr := endpoint(t)
	l, err := listen(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, e := l.Accept()
		if e == nil {
			var b [8]byte
			c.Read(b[:])
			c.Close()
		}
	}()
	if result, ok := Try(addr, "https://test.example/"); !ok || result["error"] == "" {
		t.Fatal("an interrupted in-flight request would be repeated", result, ok)
	}
}
