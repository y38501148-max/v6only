package v6core

import (
	"errors"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"
)

// A usable network answer can coexist with failed supplemental queries.
type dnsAnswer struct {
	msg      *dns.Msg
	err      error
	partial  bool
	conflict bool
	target   string
	alias    dnsTask
	expires  time.Time
}

// Retain negative evidence independently of which wire reply is returned.
// A later, empty NOERROR must not erase the first observed CNAME.
func (a *dnsAnswer) observeTarget(target string) {
	if target == "" {
		return
	}
	a.conflict = a.conflict || a.target != "" && a.target != target
	a.target = target
}

func (a dnsAnswer) copy() dnsAnswer {
	if a.msg != nil {
		a.msg = a.msg.Copy()
	}
	return a
}

func dnsName(name string) string {
	return strings.TrimSuffix(strings.ToLower(name), ".")
}

func validateReply(q, a *dns.Msg) error {
	if a == nil || !a.Response || a.Truncated || a.Opcode != dns.OpcodeQuery || a.Id != q.Id || len(a.Question) != 1 ||
		a.Question[0].Qclass != q.Question[0].Qclass || a.Question[0].Qtype != q.Question[0].Qtype ||
		!strings.EqualFold(a.Question[0].Name, q.Question[0].Name) ||
		(a.Rcode != dns.RcodeSuccess && a.Rcode != dns.RcodeNameError) {
		return errors.New("invalid DNS answer")
	}
	return nil
}

// Only records reachable from the question through an unambiguous IN CNAME
// chain can contribute addresses. Records are not necessarily in wire order.
type answerPath struct {
	aliases  []string
	aliasTTL uint32
	ttl      uint32
	ips      []net.IP
}

func readPath(host string, m *dns.Msg, kind uint16, public bool) (answerPath, error) {
	p := answerPath{ttl: ^uint32(0)}
	if m == nil || m.Rcode != dns.RcodeSuccess {
		return p, nil
	}
	name := dnsName(host)
	origin := name
	for {
		var next string
		for _, rr := range m.Answer {
			c, ok := rr.(*dns.CNAME)
			if !ok || c.Hdr.Class != dns.ClassINET || dnsName(c.Hdr.Name) != name {
				continue
			}
			target := dnsName(c.Target)
			if target == "" || (next != "" && next != target) || len(p.aliases) >= 16 || target == origin || slices.Contains(p.aliases, target) {
				return answerPath{}, errors.New("invalid DNS alias chain")
			}
			next = target
			p.ttl = min(p.ttl, c.Hdr.Ttl)
		}
		if next == "" {
			break
		}
		if public && (campusDomain(next) || net.ParseIP(next) != nil) {
			return answerPath{}, errors.New("invalid public alias")
		}
		p.aliases = append(p.aliases, next)
		name = next
	}
	p.aliasTTL = p.ttl
	var invalid bool
	for _, rr := range m.Answer {
		h := rr.Header()
		if h.Rrtype != kind {
			continue
		}
		if h.Class != dns.ClassINET || dnsName(h.Name) != name {
			invalid = true
			continue
		}
		var ip net.IP
		switch v := rr.(type) {
		case *dns.AAAA:
			if v.AAAA.To4() == nil {
				ip = v.AAAA.To16()
			}
		case *dns.A:
			ip = v.A.To4()
		}
		if ip == nil || (kind == dns.TypeAAAA && (ip.IsUnspecified() || ip.IsMulticast())) ||
			(public && (!ip.IsGlobalUnicast() || ip.IsPrivate())) {
			invalid = true
			continue
		}
		p.ips = append(p.ips, ip)
		p.ttl = min(p.ttl, h.Ttl)
	}
	if invalid && (len(p.ips) == 0 || !public) {
		return answerPath{}, errors.New("no usable address for DNS question")
	}
	return p, nil
}

func hasAAAA(m *dns.Msg) bool {
	if m == nil || len(m.Question) != 1 || m.Question[0].Qtype != dns.TypeAAAA {
		return false
	}
	p, _ := readPath(m.Question[0].Name, m, dns.TypeAAAA, false)
	return len(p.ips) != 0
}

func (p answerPath) result() Result {
	return Result{V6: p.ips, TTL: time.Duration(min(p.ttl, 60)) * time.Second}
}

// Bound both alias and negative caching downstream. Clamping the SOA alone
// would leave a client following the old CDN chain for minutes.
func limitNegative(m *dns.Msg, window time.Duration) {
	limit := uint32(window / time.Second)
	for _, section := range [][]dns.RR{m.Answer, m.Ns} {
		for _, rr := range section {
			h := rr.Header()
			h.Ttl = min(h.Ttl, limit)
			if soa, ok := rr.(*dns.SOA); ok {
				soa.Minttl = min(soa.Minttl, h.Ttl)
			}
		}
	}
}
