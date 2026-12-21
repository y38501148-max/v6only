package v6core

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/miekg/dns"
)

func campusDomain(host string) bool {
	host = dnsName(host)
	if host == "buaa.edu.cn" || !strings.Contains(host, ".") {
		return true
	}
	for _, suffix := range []string{".buaa.edu.cn", ".local", ".internal", ".lan", ".home", ".arpa", ".localhost"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// A resolver can send us to an unreachable CDN edge even though another IPv6
// edge is healthy. Give the network answer a head start, then try supplemental
// AAAA addresses within the same connection budget. Never dial an A record.
func (r *Router) dialIPv6(ctx context.Context, host, port string, primary []net.IP) (net.Conn, error) {
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if net.ParseIP(name) != nil {
		name = r.domain(name)
	}
	campus := name != "" && campusDomain(name)
	// Eight IPv6 attempts across network answers, source ports and extra CDN edges.
	// Prefer distinct destinations, reserving two slots for alternate DNS.
	if !campus && len(primary) > 0 && r.canRace(primary[0]) {
		limit := 8
		if name != "" && r.canSupplement(name) {
			limit = 6
		}
		// Reserve two primary source-port retries even for a large RRset.
		primary = primary[:min(len(primary), limit-2)]
		ctx = context.WithValue(ctx, raceLimitKey{}, limit)
	}
	if name == "" || campus || !r.canSupplement(name) {
		return r.family(ctx, primary, port, "tcp6", !campus)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(r.cfg.FamilyTimeoutMS)*time.Millisecond)
	defer cancel()
	type result struct {
		conn net.Conn
		err  error
	}
	answers := make(chan result)
	run := func(dial func() (net.Conn, error)) {
		go func() {
			c, e := dial()
			select {
			case answers <- result{c, e}:
			case <-ctx.Done():
				if c != nil {
					c.Close()
				}
			}
		}()
	}
	run(func() (net.Conn, error) { return r.family(ctx, primary, port, "tcp6", true) })
	timer := time.NewTimer(time.Duration(r.tuning.Load().Alternate) * time.Millisecond)
	defer timer.Stop()
	pending, launched := 1, false
	launchAlternate := func() {
		launched = true
		pending++
		run(func() (net.Conn, error) {
			queryCtx, stop := context.WithTimeout(ctx, supplementalBudget)
			defer stop()
			answer := r.supplementalAAAA(queryCtx, name)
			if answer.err != nil {
				return nil, answer.err
			}
			msg := answer.msg
			ips := []net.IP{}
			ttl := 30 * time.Second
			for _, rr := range msg.Answer {
				if v := time.Duration(rr.Header().Ttl) * time.Second; v < ttl {
					ttl = v
				}
				if a, ok := rr.(*dns.AAAA); ok {
					duplicate := false
					for _, ip := range primary {
						if ip.Equal(a.AAAA) {
							duplicate = true
							break
						}
					}
					if !duplicate {
						ips = append(ips, a.AAAA)
					}
				}
			}
			if len(ips) == 0 {
				// The supplemental cache may have supplied the primary set.
				// Use the two reserved attempts on another source-port window.
				if ctx.Value(raceLimitKey{}) != nil && len(primary) > 0 {
					ip := primary[min(1, len(primary)-1)]
					return r.raceN(ctx, net.JoinHostPort(ip.String(), port), 2)
				}
				return nil, errors.New("no additional IPv6 addresses")
			}
			if ctx.Value(raceLimitKey{}) != nil {
				ips = ips[:min(len(ips), 2)]
			}
			c, e := r.family(ctx, ips, port, "tcp6", false)
			if e == nil {
				// Reuse the working edge for subsequent connections, only while
				// both the original and supplemental DNS answers remain valid.
				r.mu.Lock()
				if entry, ok := r.cache[name]; ok && time.Now().Before(entry.until) {
					merged := append([]net.IP{}, entry.result.V6...)
					for _, ip := range ips {
						seen := false
						for _, old := range merged {
							if old.Equal(ip) {
								seen = true
								break
							}
						}
						if !seen {
							merged = append(merged, ip)
						}
					}
					entry.result.V6 = merged
					if until := time.Now().Add(ttl); until.Before(entry.until) {
						entry.until = until
					}
					r.cache[name] = entry
				}
				r.mu.Unlock()
			}
			return c, e
		})
	}
	var last error
	for pending > 0 {
		select {
		case a := <-answers:
			pending--
			if a.err == nil {
				return a.conn, nil
			}
			last = a.err
			if !launched {
				timer.Stop()
				launchAlternate()
			}
		case <-timer.C:
			if !launched {
				launchAlternate()
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, last
}
