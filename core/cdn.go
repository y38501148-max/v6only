package v6core

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/miekg/dns"
)

const recentWindow = 10 * time.Minute

var errConflictingDNS = errors.New("各入口返回的 CDN 别名不一致，仍未查到 AAAA。严格模式已阻止本次 IPv4 连接，请重试")
var errNoV6 = errors.New("未获得可用的 AAAA 记录，已按 IPv6 策略阻止 IPv4 连接")

func (r *Router) recentIPv6(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		host = r.domain(ip.String())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Now().Before(r.recentV6[dnsName(host)].until)
}
func (r *Router) previousAlias(host string) dnsTask {
	r.mu.Lock()
	defer r.mu.Unlock()
	task := r.recentV6[host].alias
	if time.Now().Before(task.aliasUntil) {
		task.purpose = "remembered"
		return task
	}
	return dnsTask{}
}
func (r *Router) supplementalAAAA(ctx context.Context, host string) dnsAnswer {
	return r.supplementWithHint(ctx, host, nil)
}
func (r *Router) supplementWithHint(ctx context.Context, host string, aliasHint <-chan struct{}) dnsAnswer {
	host = dnsName(host)
	if !r.canSupplement(host) {
		return dnsAnswer{err: errors.New("supplemental DNS unavailable for this name")}
	}
	return r.cachedDNS(ctx, "public/"+host, func() dnsAnswer {
		if time.Now().Unix() < r.retryDNS.Load() && !r.pinnedV6(host) && !r.recentIPv6(host) {
			return dnsAnswer{err: errors.New("supplemental resolver cooling down")}
		}
		a := r.supplementalSources(ctx, host, aliasHint)
		if a.err == nil {
			r.dnsFailures.Store(0)
			r.retryDNS.Store(0)
		} else if ctx.Err() == nil && r.dnsFailures.Add(1) >= 3 {
			r.retryDNS.Store(time.Now().Unix() + int64(r.tuning.Load().Retry))
			r.dnsFailures.Store(0)
		}
		return a
	})
}

func (r *Router) publicSources(host string) []dnsSource {
	if r.cfg.Preferences.DoH {
		return r.doh
	}
	var sources []dnsSource
	servers := r.cfg.IPv6DNS
	if r.bundledDNS() {
		servers = append(append([]string{}, servers...), "119.29.29.29")
	}
	seen := map[string]bool{}
	for _, ip := range servers {
		if seen[ip] || ip == "" {
			continue
		}
		seen[ip] = true
		for _, proto := range []string{"udp", "tcp"} {
			sources = append(sources, dnsSource{server: ip, proto: proto})
		}
	}
	if r.pinnedV6(host) && !r.bundledDNS() {
		for _, s := range r.doh {
			if s.provider == tencentDoH {
				sources = append(sources, s)
			}
		}
	}
	return sources
}

// Flatten compatible addresses rather than combining disjoint CNAME chains.
// An A query can supply a valid alias, but never an IPv4 destination here.
func addAddresses(out *dns.Msg, host string, a dnsResponse) {
	ttl := min(a.path.ttl, 30)
	if !a.task.aliasUntil.IsZero() {
		left := time.Until(a.task.aliasUntil)
		if left <= 0 {
			return
		}
		ttl = min(ttl, uint32(left/time.Second))
	}
next:
	for _, ip := range a.path.ips {
		for _, rr := range out.Answer {
			if rr.(*dns.AAAA).AAAA.Equal(ip) {
				rr.Header().Ttl = min(ttl, rr.Header().Ttl)
				continue next
			}
		}
		if len(out.Answer) >= 8 {
			return
		}
		out.Answer = append(out.Answer, &dns.AAAA{Hdr: dns.RR_Header{Name: dns.Fqdn(host), Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: ttl}, AAAA: ip})
	}
}

const (
	maxAliases    = 4
	maxConcurrent = 8
)

func (r *Router) bundledDNS() bool {
	s := r.cfg.IPv6DNS
	return (len(s) == 2 || len(s) == 4 && s[0] == "2400:3200::1" && s[1] == "2400:3200:baba::1") &&
		s[len(s)-2] == "223.5.5.5" && s[len(s)-1] == "223.6.6.6"
}

func (r *Router) recoveryTasks(host string, first dnsSource) []dnsTask {
	if !r.cfg.Preferences.DoH && !r.bundledDNS() {
		// A custom server list must not cause additional public providers
		// or client-subnet hints to be used.
		return []dnsTask{{name: host, source: first, kind: dns.TypeA, purpose: "aliases"}}
	}
	// The same operators' HTTPS endpoints give an independent check even
	// when the network returns identical cached packets for every UDP IP.
	var tasks []dnsTask
	if !r.cfg.Preferences.DoH {
		for _, s := range r.doh {
			tasks = append(tasks, dnsTask{name: host, source: s, kind: dns.TypeAAAA, purpose: "check"})
		}
	}
	for _, s := range r.doh[:2] {
		tasks = append(tasks, dnsTask{name: host, source: s, kind: dns.TypeA, purpose: "aliases"})
	}
	for _, s := range r.doh {
		for _, hint := range s.views {
			tasks = append(tasks, dnsTask{name: host, source: s, kind: dns.TypeAAAA, purpose: "view", subnet: net.ParseIP(hint)})
		}
	}
	return tasks
}

// Recheck only after conflicting unhinted answers. Try an A view per
// provider and a final AAAA on independent sessions, behind normal checks
// and within the same per-name deadline. Never expand a custom server list.
func (r *Router) conflictTasks(host string) []dnsTask {
	if !r.cfg.Preferences.DoH && !r.bundledDNS() {
		return nil
	}
	var tasks []dnsTask
	queried := make(map[string]bool)
	for _, s := range r.doh {
		if len(s.views) > 0 && !queried[s.provider] && net.ParseIP(s.server).To4() != nil {
			queried[s.provider] = true
			tasks = append(tasks, dnsTask{name: host, kind: dns.TypeA, purpose: "view", source: s, subnet: net.ParseIP(s.views[0])})
		}
	}
	for _, s := range r.doh {
		if net.ParseIP(s.server).To4() != nil {
			tasks = append(tasks, dnsTask{name: host, kind: dns.TypeAAAA, purpose: "recheck", source: s})
		}
	}
	return tasks
}

// Start with one ingress per provider. A negative, an error or a short timer
// releases the rest. Keep in-flight work bounded both per name and per router.
func (r *Router) supplementalSources(ctx context.Context, host string, aliasHint <-chan struct{}) dnsAnswer {
	ctx, cancel := context.WithTimeout(ctx, supplementalBudget)
	defer cancel()
	sources := r.publicSources(host)
	if len(sources) == 0 {
		return dnsAnswer{err: errors.New("no public DNS servers configured")}
	}
	q := new(dns.Msg)
	q.SetQuestion(dns.Fqdn(host), dns.TypeAAAA)
	out := new(dns.Msg).SetReply(q)
	out.RecursionAvailable = true

	var queue, backups []dnsTask
	for i, s := range sources {
		task := dnsTask{source: s, name: host, kind: dns.TypeAAAA, purpose: "public"}
		if r.cfg.Preferences.DoH && i >= 2 || s.proto == "tcp" {
			backups = append(backups, task)
		} else {
			queue = append(queue, task)
		}
	}
	hedge := time.NewTimer(hedgeDelay(ctx, time.Duration(r.tuning.Load().Hedge)*time.Millisecond))
	defer hedge.Stop()
	aliases := map[string]bool{}
	if task := r.previousAlias(host); task.name != "" {
		queue = append(queue, task)
		aliases[task.name] = true
	}

	var checked bool
	var checkA dnsTask
	var checkAfter <-chan time.Time
	var recheck <-chan time.Time
	var empty dnsAnswer
	var last error
	var settle <-chan time.Time
	var learned dnsTask
	recoverCDN := func(first dnsSource) {
		if checked || settle != nil {
			return
		}
		checked = true
		sentCheck := checkA.name != "" && checkAfter == nil
		checkAfter = nil
		// Prioritize the independent HTTPS checks over additional raw TCP
		// attempts. If the normal first wave is still active, keep its lead.
		dst := &queue
		if len(backups) > 0 {
			dst = &backups
		}
		var priority []dnsTask
		for _, job := range r.recoveryTasks(host, first) {
			if sentCheck && job.kind == dns.TypeA && job.source.server == checkA.source.server && job.source.proto == checkA.source.proto {
				continue
			}
			if job.purpose == "check" {
				priority = append(priority, job)
			} else {
				*dst = append(*dst, job)
			}
		}
		*dst = append(priority, (*dst)...)
	}
	results := make(chan dnsResponse, maxConcurrent)
	pending := 0
collect:
	for pending > 0 || len(queue) > 0 || checkAfter != nil || recheck != nil {
		if pending == 0 && len(queue) == 0 && checkAfter != nil {
			queue = append(queue, checkA)
			checkAfter = nil
		}
		for pending < maxConcurrent && len(queue) > 0 {
			task := queue[0]
			queue = queue[1:]
			pending++
			go func() { results <- r.ask(ctx, task) }()
		}
		select {
		case a := <-results:
			pending--
			if len(backups) > 0 {
				queue = append(queue, backups...)
				backups = nil
				hedge.Stop()
			}
			if a.err != nil {
				last = a.err
				continue
			}
			if (a.task.purpose == "public" || a.task.purpose == "check") && (empty.msg == nil || a.msg.Rcode == dns.RcodeSuccess) {
				empty.msg = a.msg
			}
			alias := a.aliasTask(host)
			if a.task.kind == dns.TypeAAAA && len(a.path.ips) > 0 {
				addAddresses(out, host, a)
				if learned.name == "" {
					learned = alias
					if !a.task.aliasUntil.IsZero() {
						learned = a.task
					}
				}
				if len(out.Answer) > 0 && settle == nil {
					queue = nil
					checkAfter = nil
					recheck = nil
					settle = time.After(hedgeDelay(ctx, 35*time.Millisecond))
					// An ECS result's alias may have closer nodes for this network.
					if a.task.purpose == "view" && alias.name != "" && !aliases[alias.name] && len(aliases) < maxAliases {
						queue = append(queue, alias)
					}
				}
				continue
			}
			if settle != nil {
				continue
			}
			if alias.name == "" {
				// Some recursive resolvers omit the alias entirely on AAAA
				// NODATA. One delayed A lookup can still reveal the chain.
				if !checked && checkA.name == "" && a.task.purpose == "public" && a.msg.Rcode == dns.RcodeSuccess {
					checkA = dnsTask{name: host, source: a.task.source, kind: dns.TypeA, purpose: "aliases"}
					checkAfter = time.After(hedgeDelay(ctx, 120*time.Millisecond))
				}
				continue
			}
			if a.task.purpose != "view" && !empty.conflict {
				empty.observeTarget(alias.name)
				if empty.conflict && (r.cfg.Preferences.DoH || r.bundledDNS()) {
					// Let an in-flight terminal or alternate view win before
					// opening new sessions solely for an unresolved conflict.
					recheck = time.After(hedgeDelay(ctx, 150*time.Millisecond))
				}
			}
			if !aliases[alias.name] && len(aliases) < maxAliases {
				aliases[alias.name] = true
				queue = append([]dnsTask{alias}, queue...)
			}
			recoverCDN(a.task.source)
		case <-aliasHint:
			aliasHint = nil
			recoverCDN(sources[0])
		case <-checkAfter:
			queue = append(queue, checkA)
			checkAfter = nil
		case <-recheck:
			recheck = nil
			queue = append(queue, r.conflictTasks(host)...)
		case <-hedge.C:
			queue = append(queue, backups...)
			backups = nil
		case <-settle:
			break collect
		case <-ctx.Done():
			last = ctx.Err()
			break collect
		}
	}
	if len(out.Answer) > 0 {
		return dnsAnswer{msg: out, alias: learned}
	}
	if empty.msg != nil {
		empty.partial = last != nil
		return empty
	}
	if last == nil {
		last = errors.New("no usable DNS answers")
	}
	return dnsAnswer{err: last}
}

// Query only an actual CNAME target. Do not follow local names, extend a
// chain's TTL, or recurse through an unbounded sequence of new questions.
func (a dnsResponse) aliasTask(host string) dnsTask {
	if len(a.path.aliases) == 0 || !a.task.aliasUntil.IsZero() || a.path.aliasTTL == 0 {
		return dnsTask{}
	}
	name := a.path.aliases[len(a.path.aliases)-1]
	if !validHost(name) || campusDomain(name) || net.ParseIP(name) != nil || name == host {
		return dnsTask{}
	}
	return dnsTask{name: name, source: a.task.source, kind: dns.TypeAAAA, purpose: "terminal", aliasUntil: time.Now().Add(time.Duration(min(a.path.aliasTTL, 600)) * time.Second)}
}

// A TUN client can know a working IPv6 endpoint from its own resolver or a
// hosts entry. Do not turn that connection into IPv4 on a weaker DNS answer.
func (r *Router) forwardTarget(ctx context.Context, host string, original net.IP) (Result, error) {
	result, err := r.forwardAddresses(ctx, host)
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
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
