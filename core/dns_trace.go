package v6core

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/miekg/dns"
)

// Only an explicit probe records per-request detail. Ordinary DNS traffic
// neither retains this transcript nor exposes it via the health endpoint.
type dnsTraceKey struct{}
type dnsTrace struct {
	mu       sync.Mutex
	cache    string
	attempts []dnsAttempt
}
type dnsAttempt struct {
	View      string   `json:"view,omitempty"`
	Source    string   `json:"source"`
	Transport string   `json:"transport"`
	Provider  string   `json:"provider,omitempty"`
	Name      string   `json:"name"`
	Type      string   `json:"type"`
	Purpose   string   `json:"purpose"`
	Status    string   `json:"status"`
	Elapsed   int64    `json:"ms"`
	Aliases   []string `json:"cnames,omitempty"`
	Addresses []string `json:"aaaa,omitempty"`
}

func traceFor(ctx context.Context) *dnsTrace {
	t, _ := ctx.Value(dnsTraceKey{}).(*dnsTrace)
	return t
}
func (t *dnsTrace) begin(ctx context.Context, q dnsTask) func(dnsResponse) {
	start := time.Now()
	s := q.source
	d := dnsAttempt{Source: s.server, Transport: s.proto, Provider: s.provider, Name: q.name, Type: dns.TypeToString[q.kind], Purpose: q.purpose, Status: "canceled", Elapsed: -1}
	if q.subnet != nil {
		d.View = q.subnet.String() + "/24"
		if q.subnet.To4() != nil {
			d.View = q.subnet.String() + "/16"
		}
	}
	t.mu.Lock()
	index := len(t.attempts)
	if index < 48 {
		t.attempts = append(t.attempts, d)
	}
	t.mu.Unlock()
	return func(a dnsResponse) {
		if index >= 48 {
			return
		}
		d.Status = "nodata"
		d.Elapsed = time.Since(start).Milliseconds()
		d.Aliases = a.path.aliases
		var ne net.Error
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded) && a.err != nil:
			d.Status = "timeout"
		case errors.Is(a.err, context.Canceled):
			d.Status = "canceled"
		case errors.Is(a.err, context.DeadlineExceeded) || (errors.As(a.err, &ne) && ne.Timeout()):
			d.Status = "timeout"
		case a.err != nil:
			d.Status = "failed"
		case a.msg.Rcode == dns.RcodeNameError:
			d.Status = "nxdomain"
		case len(a.path.ips) > 0:
			d.Status = "answer"
			if q.kind == dns.TypeAAAA {
				for _, ip := range a.path.ips {
					d.Addresses = append(d.Addresses, ip.String())
				}
			}
		case len(a.path.aliases) > 0:
			d.Status = "cname"
		}
		t.mu.Lock()
		t.attempts[index] = d
		t.mu.Unlock()
	}
}

func (t *dnsTrace) report(out map[string]any, r *Router, host string, result Result, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	status := "no_aaaa"
	switch {
	case net.ParseIP(host) != nil:
		status = "literal"
		t.cache = "none"
	case r.rule(host) == "ipv4" || (r.cfg.ChatGPTIPv4 && isChatGPT(host)):
		status = "ipv4_policy"
		t.cache = "none"
	case len(result.V6) > 0:
		status = "ipv6"
	case result.conflict:
		status = "dns_conflict"
	case result.partial:
		status = "dns_partial"
	case err != nil && !errors.Is(err, errNoV6):
		status = "dns_failed"
	}
	out["dns_status"] = status
	out["dns_cache"] = t.cache
	out["dns_attempts"] = append([]dnsAttempt(nil), t.attempts...)
	out["ipv6_guard"] = r.requireV6(host) || errors.Is(err, errConflictingDNS)
	out["dns_partial"] = result.partial
}
