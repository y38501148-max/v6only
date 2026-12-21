package v6core

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/miekg/dns"
)

const (
	negativeWindow = 5 * time.Second
	partialWindow  = time.Second
)

type dnsCached struct {
	dnsAnswer
	stored, until time.Time
}
type dnsPending struct {
	done     chan struct{}
	answer   dnsAnswer
	canceled bool
}

func (r *Router) query(ctx context.Context, host string, qtype uint16) (*dns.Msg, error) {
	a := r.queryRecords(ctx, host, qtype)
	return a.msg, a.err
}

func (r *Router) queryRecords(ctx context.Context, host string, qtype uint16) dnsAnswer {
	host = dnsName(host)
	key := fmt.Sprintf("%s/%d", host, qtype)
	a := r.cachedDNS(ctx, key, func() dnsAnswer {
		answer := r.queryOnce(ctx, host, qtype)
		if qtype == dns.TypeAAAA && ctx.Err() == nil && hasAAAA(answer.msg) {
			r.noteIPv6(host, answer.alias)
		}
		return answer
	})
	if a.msg != nil && qtype == dns.TypeAAAA && !hasAAAA(a.msg) {
		limitNegative(a.msg, a.negativeTTL())
	}
	return a
}

func (a dnsAnswer) negativeTTL() time.Duration {
	if a.partial || a.conflict {
		return partialWindow
	}
	return negativeWindow
}

func (a dnsAnswer) lifetime() time.Duration {
	if a.err != nil || a.msg == nil {
		return time.Second
	}
	m := a.msg
	ttl := 30 * time.Second
	if len(m.Question) == 1 && m.Question[0].Qtype == dns.TypeAAAA && !hasAAAA(m) {
		ttl = a.negativeTTL()
	}
	for _, section := range [][]dns.RR{m.Answer, m.Ns} {
		for _, rr := range section {
			v := rr.Header().Ttl
			if soa, ok := rr.(*dns.SOA); ok {
				v = min(v, soa.Minttl)
			}
			ttl = min(ttl, time.Duration(v)*time.Second)
		}
	}
	if !a.expires.IsZero() {
		ttl = min(ttl, time.Until(a.expires))
	}
	return ttl
}

func (r *Router) cachedQuery(ctx context.Context, key string, lookup func() (*dns.Msg, error)) (*dns.Msg, error) {
	a := r.cachedDNS(ctx, key, func() dnsAnswer {
		m, err := lookup()
		return dnsAnswer{msg: m, err: err}
	})
	return a.msg, a.err
}

func (r *Router) cachedDNS(ctx context.Context, key string, lookup func() dnsAnswer) dnsAnswer {
	r.queries.Add(1)
	var pending *dnsPending
	for {
		if ctx.Err() != nil {
			return dnsAnswer{err: ctx.Err()}
		}
		r.queryMu.Lock()
		if cached, ok := r.queryCache[key]; ok && time.Now().Before(cached.until) {
			r.queryMu.Unlock()
			r.hits.Add(1)
			traceCache(ctx, key, "hit")
			a := cached.copy()
			if m := a.msg; m != nil {
				elapsed := uint32(time.Since(cached.stored) / time.Second)
				if len(m.Question) == 1 && m.Question[0].Qtype == dns.TypeAAAA && !hasAAAA(m) {
					limitNegative(m, a.negativeTTL())
				}
				for _, section := range [][]dns.RR{m.Answer, m.Ns, m.Extra} {
					for _, rr := range section {
						h := rr.Header()
						if h.Rrtype != dns.TypeOPT {
							h.Ttl -= min(h.Ttl, elapsed)
						}
					}
				}
			}
			return a
		}
		if current := r.queryPending[key]; current != nil {
			r.queryMu.Unlock()
			select {
			case <-current.done:
				// A canceled speculative owner must not fail other callers.
				if current.canceled {
					continue
				}
				traceCache(ctx, key, "shared")
				return current.answer.copy()
			case <-ctx.Done():
				return dnsAnswer{err: ctx.Err()}
			}
		}
		pending = &dnsPending{done: make(chan struct{})}
		r.queryPending[key] = pending
		r.queryMu.Unlock()
		break
	}
	a := lookup()
	now := time.Now()
	ttl := a.lifetime()
	a.expires = now.Add(ttl)
	r.queryMu.Lock()

	pending.canceled = ctx.Err() != nil
	if !pending.canceled && ttl > 0 {
		if len(r.queryCache) >= 8192 {
			for k := range r.queryCache {
				delete(r.queryCache, k)
				if len(r.queryCache) <= 7680 {
					break
				}
			}
		}
		r.queryCache[key] = dnsCached{dnsAnswer: a, stored: now, until: a.expires}
	}
	pending.answer = a
	delete(r.queryPending, key)
	close(pending.done)
	r.queryMu.Unlock()
	return a.copy()
}

// A newly observed positive supersedes any older empty public or combined
// reply. This never extends an address's lifetime or saves names to disk.
type v6Observation struct {
	until time.Time
	alias dnsTask
}

func (r *Router) noteIPv6(name string, alias dnsTask) {
	name = dnsName(name)
	if r.Light() || campusDomain(name) || net.ParseIP(name) != nil {
		return
	}
	r.queryMu.Lock()
	for _, key := range []string{name + "/28", "public/" + name} {
		if old, ok := r.queryCache[key]; ok && !hasAAAA(old.msg) {
			delete(r.queryCache, key)
		}
	}
	r.queryMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.cache[name]; ok && len(old.result.V6) == 0 {
		delete(r.cache, name)
	}
	now := time.Now()
	if len(r.recentV6) >= 4096 {
		for k, seen := range r.recentV6 {
			if !now.Before(seen.until) {
				delete(r.recentV6, k)
			}
		}
		if len(r.recentV6) >= 4096 {
			for k := range r.recentV6 {
				delete(r.recentV6, k)
				if len(r.recentV6) <= 3840 {
					break
				}
			}
		}
	}
	if alias.name == "" {
		alias = r.recentV6[name].alias
	}
	r.recentV6[name] = v6Observation{until: now.Add(recentWindow), alias: alias}
}

func traceCache(ctx context.Context, key, state string) {
	if strings.HasSuffix(key, "/28") || strings.HasPrefix(key, "public/") || strings.HasPrefix(key, "netease/") || key == "addresses" {
		if t := traceFor(ctx); t != nil {
			t.mu.Lock()
			t.cache = state
			t.mu.Unlock()
		}
	}
}
