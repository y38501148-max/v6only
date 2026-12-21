package v6core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/miekg/dns"
)

const supplementalBudget = 1500 * time.Millisecond

type dnsTask struct {
	name    string
	kind    uint16
	purpose string
	source  dnsSource
	// CNAME expiry limits addresses obtained by a separate terminal query.
	aliasUntil time.Time
	subnet     net.IP
}
type dnsResponse struct {
	task dnsTask
	path answerPath
	msg  *dns.Msg
	err  error
}

// Each request is bound to one endpoint. UDP, TCP and encrypted DNS apply
// identical question, alias and address checks.
func (r *Router) ask(ctx context.Context, task dnsTask) (a dnsResponse) {
	s := task.source
	// A dropped UDP request must release its worker while there is still
	// time for TCP and authenticated checks, including other hostnames.
	if task.purpose != "network" && s.proto == "udp" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 450*time.Millisecond)
		defer cancel()
	}
	a.task = task
	if trace := traceFor(ctx); trace != nil {
		finish := trace.begin(ctx, task)
		defer func() { finish(a) }()
	}
	public := task.purpose != "network"
	if public {
		select {
		case r.publicSlots <- struct{}{}:
			defer func() { <-r.publicSlots }()
		case <-ctx.Done():
			a.err = ctx.Err()
			return
		}
	}
	if ctx.Err() != nil {
		a.err = ctx.Err()
		return
	}
	if s.client != nil {
		q := upstreamQuestion(task.name, task.kind, task.subnet)
		a.msg, a.err = s.queryHTTPS(ctx, q, task.purpose == "recheck")
	} else {
		a.msg, a.err = r.exchangeDNSSubnet(ctx, task.name, task.kind, s.server, s.proto, task.subnet)
	}
	if a.err == nil && (task.kind == dns.TypeA || task.kind == dns.TypeAAAA) {
		a.path, a.err = readPath(task.name, a.msg, task.kind, public)
	}
	if a.err != nil {
		a.msg = nil
		if ctx.Err() != nil {
			a.err = ctx.Err()
		}
	}
	return
}

func upstreamQuestion(host string, qtype uint16, subnet net.IP) *dns.Msg {
	q := new(dns.Msg)
	q.SetQuestion(dns.Fqdn(host), qtype)
	q.SetEdns0(1232, false)
	if subnet != nil {
		family, mask := uint16(2), uint8(24)
		if subnet.To4() != nil {
			family, mask = 1, 16
		}
		q.IsEdns0().Option = append(q.IsEdns0().Option, &dns.EDNS0_SUBNET{
			Code: dns.EDNS0SUBNET, Family: family, SourceNetmask: mask,
			Address: append(net.IP(nil), subnet...),
		})
	}
	return q
}

// Resolver connections can hit the same broken IPv6 path as the origin.
// Keep the race smaller than the application connection's own port budget.
func (r *Router) dnsDial(ctx context.Context, proto, addr string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(addr)
	if proto == "tcp" && r.canRace(net.ParseIP(host)) {
		return r.racePortsFor(ctx, addr, min(3, r.racePorts), false)
	}
	return r.rawDial(ctx, proto, addr)
}

func (r *Router) exchangeDNSSubnet(ctx context.Context, host string, qtype uint16, server, proto string, subnet net.IP) (*dns.Msg, error) {
	if _, _, e := net.SplitHostPort(server); e != nil {
		server = net.JoinHostPort(server, "53")
	}
	q := upstreamQuestion(host, qtype, subnet)
	sub, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, e := r.dnsDial(sub, proto, server)
	if e != nil {
		return nil, e
	}
	defer c.Close()
	classify(c, "dns")
	stop := context.AfterFunc(sub, func() { c.Close() })
	defer stop()
	deadline, _ := sub.Deadline()
	if e = c.SetDeadline(deadline); e != nil {
		return nil, e
	}
	ans, _, e := (&dns.Client{Net: proto}).ExchangeWithConnContext(sub, q, &dns.Conn{Conn: c})
	if e != nil {
		return nil, e
	}
	if e = validateReply(q, ans); e != nil {
		return nil, e
	}
	return ans, nil
}

func (r *Router) queryOnce(ctx context.Context, host string, qtype uint16) dnsAnswer {
	if qtype != dns.TypeAAAA {
		return r.networkQuery(ctx, host, qtype)
	}
	if r.rule(host) == "ipv4" || (r.cfg.ChatGPTProxy == "" && r.cfg.ChatGPTIPv4 && isChatGPT(host)) {
		q := new(dns.Msg)
		q.SetQuestion(dns.Fqdn(host), qtype)
		return dnsAnswer{msg: new(dns.Msg).SetReply(q)}
	}
	if r.cfg.NeteaseIPv6 && !r.cfg.Preferences.DoH && neteaseCDNAlias(host) != "" {
		if answer, err := r.neteaseAAAA(ctx, host); err == nil {
			return dnsAnswer{msg: answer}
		}
		if ctx.Err() != nil {
			return dnsAnswer{err: ctx.Err()}
		}
	}
	if !r.canSupplement(host) {
		return r.networkAAAA(ctx, host, nil)
	}
	return r.discoverAAAA(ctx, host)
}

func (r *Router) canSupplement(host string) bool {
	return (len(r.cfg.IPv6DNS) > 0 || r.cfg.Preferences.DoH) && !campusDomain(host) && net.ParseIP(host) == nil
}

// Some resolvers return the CNAME only on A. Keep that name and its
// follow-up on the resolver which supplied it, even with public DoH enabled.
func (r *Router) networkAAAA(ctx context.Context, host string, onEmpty func(string)) dnsAnswer {
	a := r.networkQuery(ctx, host, dns.TypeAAAA)
	if a.err != nil || a.msg.Rcode != dns.RcodeSuccess || hasAAAA(a.msg) || campusDomain(host) || net.ParseIP(host) != nil {
		return a
	}
	if onEmpty != nil {
		onEmpty(a.target)
	}
	sub, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	v4 := r.queryRecords(sub, host, dns.TypeA)
	alias := v4.alias
	if alias.name == "" || alias.name == a.target || !time.Now().Before(alias.aliasUntil) {
		return a
	}
	alias.purpose = "network"
	next := r.ask(sub, alias)
	if next.err != nil {
		a.partial = true
		return a
	}
	if len(next.path.ips) > 0 {
		out := new(dns.Msg).SetReply(a.msg)
		out.RecursionAvailable = true
		addAddresses(out, host, next)
		if len(out.Answer) > 0 {
			return dnsAnswer{msg: out}
		}
	}
	return a
}

// Start with the physical DNS. A slow network resolver must not use up the
// budget for all other resolvers. An empty answer never beats a pending AAAA.
func (r *Router) discoverAAAA(ctx context.Context, host string) dnsAnswer {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	network := make(chan dnsAnswer, 1)
	empty := make(chan struct{})
	aliasHint := make(chan struct{})
	go func() {
		localCtx, stop := context.WithTimeout(ctx, supplementalBudget)
		defer stop()
		network <- r.networkAAAA(localCtx, host, func(target string) {
			// Signal the presence of a CNAME without sharing its name.
			if (r.bundledDNS() || r.cfg.Preferences.DoH) && target != "" && !campusDomain(target) {
				close(aliasHint)
			}
			close(empty)
		})
	}()
	delay := time.NewTimer(hedgeDelay(ctx, 120*time.Millisecond))
	defer delay.Stop()
	var local dnsAnswer
	select {
	case local = <-network:
		if hasAAAA(local.msg) {
			return local
		}
		network = nil
	case <-empty:
	case <-delay.C:
	case <-ctx.Done():
		return dnsAnswer{err: ctx.Err()}
	}
	public := make(chan dnsAnswer, 1)
	go func() { public <- r.supplementWithHint(ctx, host, aliasHint) }()
	var extra dnsAnswer
	for network != nil || public != nil {
		select {
		case local = <-network:
			if hasAAAA(local.msg) {
				return local
			}
			network = nil
		case extra = <-public:
			if hasAAAA(extra.msg) {
				return extra
			}
			public = nil
		case <-ctx.Done():
			return dnsAnswer{err: ctx.Err()}
		}
	}
	// Preserve split DNS and a usable IPv4-only site during a public outage.
	if local.err == nil {
		local.partial = local.partial || extra.partial || extra.err != nil
		local.conflict = local.conflict || extra.conflict
		local.observeTarget(extra.target)
		local.expires = extra.expires
		return local
	}
	extra.partial = true
	return extra
}

func hedgeDelay(ctx context.Context, delay time.Duration) time.Duration {
	if until, ok := ctx.Deadline(); ok {
		return min(delay, time.Until(until)/5)
	}
	return delay
}

// Keep the network's order for local names. For public names, hedge slow
// A queries too, so they cannot hold a usable AAAA hostage in dual-stack
// lookups. A negative AAAA also triggers the other network resolvers.
func (r *Router) networkQuery(ctx context.Context, host string, qtype uint16) dnsAnswer {
	servers := r.cfg.DNS
	if len(servers) == 0 {
		return dnsAnswer{err: errors.New("no physical DNS servers configured")}
	}
	if (qtype != dns.TypeAAAA && qtype != dns.TypeA) || campusDomain(host) || len(servers) == 1 {
		var a dnsAnswer
		for _, server := range servers {
			a = r.networkServer(ctx, host, qtype, server)
			if a.err == nil || ctx.Err() != nil {
				break
			}
		}
		return a
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan dnsAnswer, len(servers))
	run := func(s string) { results <- r.networkServer(ctx, host, qtype, s) }
	go run(servers[0])
	timer := time.NewTimer(hedgeDelay(ctx, 75*time.Millisecond))
	defer timer.Stop()
	var best dnsAnswer
	var last error
	remaining := 1
	for remaining > 0 {
		select {
		case a := <-results:
			remaining--
			if a.err != nil {
				last = a.err
			} else if qtype == dns.TypeA || hasAAAA(a.msg) {
				return a
			} else {
				best.observeTarget(a.target)
				best.partial = best.partial || a.partial
				if best.msg == nil || a.msg.Rcode == dns.RcodeSuccess {
					best.msg = a.msg
				}
			}
		case <-timer.C:
		case <-ctx.Done():
			if best.msg != nil && ctx.Err() == context.DeadlineExceeded {
				best.partial = true
				return best
			}
			return dnsAnswer{err: ctx.Err()}
		}
		if len(servers) > 1 {
			timer.Stop()
			for _, server := range servers[1:] {
				go run(server)
				remaining++
			}
			servers = nil
		}
	}
	if best.msg == nil {
		return dnsAnswer{err: last}
	}
	best.partial = best.partial || last != nil
	return best
}

func (r *Router) networkServer(ctx context.Context, host string, qtype uint16, server string) dnsAnswer {
	var last error
	for _, proto := range []string{"udp", "tcp"} {
		timeout := 2 * time.Second
		if proto == "udp" && (qtype == dns.TypeAAAA || qtype == dns.TypeA) {
			timeout = 450 * time.Millisecond
		}
		sub, cancel := context.WithTimeout(ctx, timeout)
		a := r.ask(sub, dnsTask{name: host, kind: qtype, purpose: "network", source: dnsSource{server: server, proto: proto}})
		cancel()
		if a.err == nil {
			answer := dnsAnswer{msg: a.msg}
			if len(a.path.aliases) > 0 {
				answer.target = a.path.aliases[len(a.path.aliases)-1]
				if qtype == dns.TypeA {
					answer.alias = a.aliasTask(host)
				}
			}
			// Some recursive servers return just the CNAME, without either a
			// terminal RRset or a negative SOA. Ask the same server once.
			if qtype == dns.TypeAAAA && len(a.path.ips) == 0 && len(a.msg.Ns) == 0 {
				if alias := a.aliasTask(host); alias.name != "" {
					sub, stop := context.WithTimeout(ctx, 350*time.Millisecond)
					alias.purpose = "network"
					next := r.ask(sub, alias)
					stop()
					if next.err != nil {
						answer.partial = true
					} else if len(next.path.ips) > 0 && time.Now().Before(alias.aliasUntil) {
						merged := a.msg.Copy()
						merged.Answer = append(merged.Answer, next.msg.Answer...)
						merged.AuthenticatedData = false
						if hasAAAA(merged) {
							answer.msg = merged
						}
					}
				}
			}
			return answer
		}
		last = a.err
		if ctx.Err() != nil {
			return dnsAnswer{err: ctx.Err()}
		}
	}
	return dnsAnswer{err: fmt.Errorf("DNS lookup %s: %w", host, last)}
}
