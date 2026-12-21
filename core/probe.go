package v6core

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"time"
)

func (r *Router) Metrics() map[string]any {
	return map[string]any{"policy": r.Policy(), "profile": r.cfg.Profile, "tuning": r.tuning.Load().Revision, "doh": r.cfg.Preferences.DoH, "attempts": r.attempts.Load(), "extra_wins": r.rescued.Load(), "queries": r.queries.Load(), "hits": r.hits.Load(), "udp": len(r.udpSlots), "dns": len(r.dnsSlots)}
}

type probeFlowKey struct{}

// Copy the exact dial decision for a probe without searching shared history.
func (r *Router) recordTCP(ctx context.Context, host string, c net.Conn, network, reason string) {
	f := r.record(host, c, network, reason)
	if dest, ok := ctx.Value(probeFlowKey{}).(*Flow); ok {
		*dest = f
	}
}

// Probe measures one origin without following redirects. The caller may reuse
// a live router, so do not return unrelated connections or request parameters.
func (r *Router) Probe(ctx context.Context, raw, method string) (map[string]any, error) {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, e := url.Parse(raw)
	out := map[string]any{"error": "", "policy": r.Policy()}
	if e != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		e = errors.New("请输入有效的 HTTP/HTTPS 地址")
		out["error"] = e.Error()
		return out, e
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	start := time.Now()
	diagnostics := &dnsTrace{cache: "miss"}
	resolved, e := r.Resolve(context.WithValue(ctx, dnsTraceKey{}, diagnostics), u.Hostname())
	diagnostics.report(out, r, u.Hostname(), resolved, e)
	out["dns_ms"] = time.Since(start).Milliseconds()
	v4, v6 := []string{}, []string{}
	for _, ip := range resolved.V6 {
		v6 = append(v6, ip.String())
	}
	for _, ip := range resolved.V4 {
		v4 = append(v4, ip.String())
	}
	out["a"], out["aaaa"] = v4, v6
	var mu sync.Mutex
	stages := map[string]int64{}
	var flows []Flow
	var tlsStart, write time.Time
	trace := &httptrace.ClientTrace{
		TLSHandshakeStart: func() { mu.Lock(); defer mu.Unlock(); tlsStart = time.Now() },
		TLSHandshakeDone: func(_ tls.ConnectionState, _ error) {
			mu.Lock()
			defer mu.Unlock()
			stages["tls_ms"] = time.Since(tlsStart).Milliseconds()
		},
		WroteRequest: func(_ httptrace.WroteRequestInfo) { mu.Lock(); defer mu.Unlock(); write = time.Now() },
		GotFirstResponseByte: func() {
			mu.Lock()
			defer mu.Unlock()
			if !write.IsZero() {
				stages["http_ms"] = time.Since(write).Milliseconds()
			}
		},
	}
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(c context.Context, _, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		at := time.Now()
		var flow Flow
		conn, err := r.Dial(context.WithValue(c, probeFlowKey{}, &flow), host, port)
		mu.Lock()
		defer mu.Unlock()
		stages["connect_ms"] = time.Since(at).Milliseconds()
		if err == nil {
			flows = append(flows, flow)
		}
		return conn, err
	}}
	if e == nil {
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), method, raw, nil)
		e = err
		if e == nil {
			var resp *http.Response
			resp, e = tr.RoundTrip(req)
			if e == nil {
				out["http_status"] = resp.StatusCode
				resp.Body.Close()
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for k, v := range stages {
		out[k] = v
	}
	out["duration_ms"] = time.Since(start).Milliseconds()
	out["flows"] = flows
	out["metrics"] = r.Metrics()
	if e != nil {
		out["error"] = e.Error()
	}
	return out, e
}
