package v6core

import (
	"bytes"
	"context"
	"errors"
	"github.com/miekg/dns"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Bootstrap through literal addresses on the protected interface, retaining
// the hostname for HTTPS validation. Never send campus names to this resolver.
func (r *Router) dohClient() *http.Client {
	transport := &http.Transport{ForceAttemptHTTP2: true, MaxConnsPerHost: 4, IdleConnTimeout: 45 * time.Second, MaxResponseHeaderBytes: 16384,
		DialContext: func(ctx context.Context, _, target string) (net.Conn, error) {
			var last error
			servers := []string{"[2400:3200::1]:443", "223.5.5.5:443"}
			if target == "doh.pub:443" {
				servers = []string{"1.12.12.12:443", "120.53.53.53:443"}
			} else if target != "dns.alidns.com:443" {
				return nil, errors.New("unsupported DoH endpoint")
			}
			for _, addr := range servers {
				sub, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
				c, err := r.rawDial(sub, "tcp", addr)
				cancel()
				if err == nil {
					classify(c, "dns")
					return c, nil
				}
				last = err
			}
			return nil, last
		}}
	return &http.Client{Transport: transport, Timeout: 1500 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func (r *Router) queryHTTPS(ctx context.Context, host, server string) (*dns.Msg, error) {
	q := new(dns.Msg)
	q.SetQuestion(dns.Fqdn(host), dns.TypeAAAA)
	q.Id = 0
	wire, err := q.Pack()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+server+"/dns-query", bytes.NewReader(wire))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/dns-message")
	req.Header.Set("Accept", "application/dns-message")
	res, err := r.doh.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.EqualFold(strings.TrimSpace(strings.Split(res.Header.Get("Content-Type"), ";")[0]), "application/dns-message") {
		return nil, errors.New("bad DoH response")
	}
	data, e := io.ReadAll(io.LimitReader(res.Body, 65536))
	if e != nil {
		return nil, e
	}
	a := new(dns.Msg)
	if len(data) > 65535 || a.Unpack(data) != nil || !a.Response || a.Truncated || a.Id != q.Id || len(a.Question) != 1 || a.Question[0] != q.Question[0] || (a.Rcode != dns.RcodeSuccess && a.Rcode != dns.RcodeNameError) {
		return nil, errors.New("invalid DoH answer")
	}
	return a, nil
}
