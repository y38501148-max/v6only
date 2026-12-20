package v6core

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/miekg/dns"
)

const negativeWindow = 5 * time.Second
const downloadHost = "sppkgprod.happyelement.com.cn"

var errNoV6 = errors.New("此域名要求 IPv6，未获得可用 AAAA，已阻止 IPv4 下载")

func (r *Router) crossCheck(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		host = r.domain(ip.String())
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == downloadHost || r.rule(host) == "ipv6"
}
func (r *Router) requireV6(host string) bool {
	return !r.Light() && r.crossCheck(host) && !r.canFallback(host) && r.rule(host) != "ipv4"
}
func hasAAAA(m *dns.Msg) bool {
	if m == nil || m.Rcode != dns.RcodeSuccess {
		return false
	}
	for _, rr := range m.Answer {
		if a, ok := rr.(*dns.AAAA); ok && a.AAAA.To4() == nil && a.AAAA.To16() != nil {
			return true
		}
	}
	return false
}

// Distinct CDN schedulers may return disjoint CNAME chains. Combine only
// addresses from the queried name's own chain, never incompatible CNAMEs.
func cdnAddresses(host string, m *dns.Msg) []dns.RR {
	if !hasAAAA(m) {
		return nil
	}
	name := strings.ToLower(dns.Fqdn(host))
	aliases := map[string]*dns.CNAME{}
	for _, rr := range m.Answer {
		if c, ok := rr.(*dns.CNAME); ok {
			aliases[strings.ToLower(c.Hdr.Name)] = c
		}
	}
	ttl := uint32(30)
	for i := 0; aliases[name] != nil; i++ {
		if i >= 16 {
			return nil
		}
		c := aliases[name]
		ttl = min(ttl, c.Hdr.Ttl)
		name = strings.ToLower(c.Target)
	}
	var result []dns.RR
	for _, rr := range m.Answer {
		a, ok := rr.(*dns.AAAA)
		if !ok || !strings.EqualFold(a.Hdr.Name, name) || a.AAAA.To4() != nil || a.AAAA.To16() == nil || a.AAAA.IsUnspecified() || a.AAAA.IsMulticast() {
			continue
		}
		result = append(result, &dns.AAAA{Hdr: dns.RR_Header{Name: dns.Fqdn(host), Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: min(ttl, a.Hdr.Ttl)}, AAAA: a.AAAA})
	}
	return result
}

func (r *Router) supplementalSources(ctx context.Context, host string) (*dns.Msg, error) {
	if campusDomain(host) {
		return nil, errors.New("network-local name")
	}
	encrypted := r.cfg.Preferences.DoH
	protected := r.crossCheck(host)
	if !encrypted && !protected {
		servers := r.cfg.IPv6DNS
		// Supply a second operator for the bundled upstreams, respecting custom lists.
		if len(servers) >= 2 && servers[len(servers)-2] == "223.5.5.5" && servers[len(servers)-1] == "223.6.6.6" {
			servers = append(append([]string{}, servers...), "119.29.29.29")
		}
		return r.queryPublicServers(ctx, host, dns.TypeAAAA, servers)
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	type answer struct {
		msg *dns.Msg
		err error
	}
	results := make(chan answer, 2)
	go func() {
		var m *dns.Msg
		var e error
		if encrypted {
			m, e = r.queryHTTPS(ctx, host, "dns.alidns.com")
		} else {
			m, e = r.queryPublicServers(ctx, host, dns.TypeAAAA, r.cfg.IPv6DNS)
		}
		results <- answer{m, e}
	}()
	go func() { m, e := r.queryHTTPS(ctx, host, "doh.pub"); results <- answer{m, e} }()
	q := new(dns.Msg)
	q.SetQuestion(dns.Fqdn(host), dns.TypeAAAA)
	out := new(dns.Msg).SetReply(q)
	out.RecursionAvailable = true
	var valid *dns.Msg
	var last error
	var settle <-chan time.Time
	seen := map[string]bool{}
collect:
	for range 2 {
		select {
		case a := <-results:
			if a.err != nil {
				last = a.err
				continue
			}
			if valid == nil || a.msg.Rcode == dns.RcodeSuccess {
				valid = a.msg
			}
			for _, rr := range cdnAddresses(host, a.msg) {
				key := rr.(*dns.AAAA).AAAA.String()
				if !seen[key] && len(out.Answer) < 8 {
					seen[key] = true
					out.Answer = append(out.Answer, rr)
				}
			}
			if len(out.Answer) > 0 {
				settle = time.After(35 * time.Millisecond)
			}
		case <-settle:
			break collect
		case <-ctx.Done():
			last = ctx.Err()
			break collect
		}
	}
	if len(out.Answer) > 0 {
		return out, nil
	}
	if valid != nil && !hasAAAA(valid) {
		return valid, nil
	}
	if last == nil {
		last = errors.New("unusable DNS answers")
	}
	return nil, last
}

// A TUN client can know a working IPv6 endpoint from its own resolver or a
// hosts entry. Do not turn that connection into IPv4 on a weaker DNS answer.
func (r *Router) forwardTarget(ctx context.Context, host string, original net.IP) (Result, error) {
	result, err := r.forwardAddresses(ctx, host)
	if err != nil && !errors.Is(err, errNoV6) {
		return Result{}, err
	}
	if len(result.V6) == 0 && original.To4() == nil && original.IsGlobalUnicast() && !original.IsPrivate() && r.rule(host) != "ipv4" {
		result.V6 = []net.IP{append(net.IP(nil), original...)}
		return result, nil
	}
	if err == nil && len(result.V6) == 0 && r.requireV6(host) {
		return Result{}, errNoV6
	}
	return result, err
}
