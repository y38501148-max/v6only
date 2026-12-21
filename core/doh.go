package v6core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/miekg/dns"
)

const (
	aliDoH     = "dns.alidns.com"
	tencentDoH = "doh.pub"
)

type dnsSource struct {
	server   string
	proto    string
	provider string
	client   *http.Client
	views    []string
}

// The first pair is the normal starting set. Fixed IPv4 /16 and IPv6 /24
// hints spread recovery queries across independent cached DNS views. No
// origin name, destination address or user subnet is part of this table.
func (r *Router) dohSources() []dnsSource {
	return []dnsSource{
		r.dohSource(aliDoH, "2400:3200::1", "120.196.0.0", "218.30.0.0"),
		r.dohSource(tencentDoH, "1.12.12.12"),
		r.dohSource(aliDoH, "223.5.5.5", "101.224.0.0", "221.6.0.0"),
		r.dohSource(tencentDoH, "120.53.53.53", "2409:8c00::", "202.96.0.0"),
		r.dohSource(aliDoH, "223.6.6.6", "240e:900::"),
		r.dohSource(aliDoH, "2400:3200:baba::1", "2408:8000::"),
	}
}

// Give each ingress its own connection pool. Otherwise an HTTP/2 connection
// keyed by provider name can handle several supposedly independent retries.
func (r *Router) dohSource(provider, ip string, views ...string) dnsSource {
	transport := &http.Transport{
		ForceAttemptHTTP2:      true,
		MaxConnsPerHost:        3,
		IdleConnTimeout:        45 * time.Second,
		MaxResponseHeaderBytes: 16384,
		DialContext: func(ctx context.Context, _, target string) (net.Conn, error) {
			if target != net.JoinHostPort(provider, "443") {
				return nil, errors.New("unexpected DoH endpoint")
			}
			sub, cancel := context.WithTimeout(ctx, 650*time.Millisecond)
			defer cancel()
			c, err := r.dnsDial(sub, "tcp", net.JoinHostPort(ip, "443"))
			if err == nil {
				classify(c, "dns")
			}
			return c, err
		},
	}
	return dnsSource{server: ip, proto: "doh", provider: provider, views: views, client: &http.Client{
		Transport: transport, Timeout: supplementalBudget,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (s dnsSource) queryHTTPS(ctx context.Context, q *dns.Msg, fresh bool) (*dns.Msg, error) {
	q.Id = 0
	wire, err := q.Pack()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+s.provider+"/dns-query", bytes.NewReader(wire))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/dns-message")
	req.Header.Set("Accept", "application/dns-message")
	client := s.client
	if fresh {
		// A resolver can select its cache by TCP connection. Do not tear down
		// the shared pool or move other names' in-flight queries to this one.
		if tr, ok := client.Transport.(*http.Transport); ok {
			once := tr.Clone()
			once.DisableKeepAlives = true
			defer once.CloseIdleConnections()
			client = &http.Client{Transport: once, Timeout: client.Timeout, CheckRedirect: client.CheckRedirect}
		}
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	contentType, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";")
	if res.StatusCode != http.StatusOK || !strings.EqualFold(strings.TrimSpace(contentType), "application/dns-message") {
		return nil, errors.New("bad DoH response")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 65536))
	if err != nil {
		return nil, err
	}
	a := new(dns.Msg)
	if len(data) > 65535 || a.Unpack(data) != nil || validateReply(q, a) != nil {
		return nil, errors.New("invalid DoH answer")
	}
	return a, nil
}
