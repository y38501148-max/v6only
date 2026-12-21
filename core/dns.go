package v6core

import (
	"context"
	"encoding/binary"
	"errors"
	"github.com/miekg/dns"
	"io"
	"log"
	"net"
	"strings"
	"time"
)

func (r *Router) DNS(ctx context.Context, wire []byte) []byte {
	q := new(dns.Msg)
	if q.Unpack(wire) != nil || len(q.Question) != 1 {
		return nil
	}
	a := new(dns.Msg)
	a.SetReply(q)
	a.RecursionAvailable = true
	question := q.Question[0]
	host := strings.TrimSuffix(strings.ToLower(question.Name), ".")
	if question.Name == healthHost && question.Qtype == dns.TypeA && question.Qclass == dns.ClassINET {
		a.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: healthHost, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 0}, A: net.ParseIP(healthAddress)}}
		b, _ := a.Pack()
		return b
	}
	if question.Qtype == dns.TypeA && question.Qclass == dns.ClassINET && r.pinnedV6(host) && r.requireV6(host) && !r.cfg.FakeDNS {
		// Do not seed application caches with an IPv4 address for a pinned family.
		b, _ := a.Pack()
		return b
	}
	if question.Qclass != dns.ClassINET {
		a.Rcode = dns.RcodeRefused
	} else if question.Qtype == dns.TypeA || question.Qtype == dns.TypeAAAA {
		// Preserve upstream NXDOMAIN/NODATA instead of turning absent names into
		// SERVFAIL or inventing an IPv4 answer for an IPv6-only origin.
		var upstream *dns.Msg
		var e error
		var found Result
		if r.LookupOverride != nil {
			found, e = r.lookup(ctx, host)
		} else {
			reply := r.queryRecords(ctx, host, question.Qtype)
			upstream, e = reply.msg, reply.err
			if reply.conflict && r.blockConflict(host) {
				e = errConflictingDNS
			}
			if upstream != nil {
				upstream.Question = q.Question
			}
		}
		if e == nil && upstream != nil && upstream.Rcode == dns.RcodeNameError {
			a = upstream
			a.Id = q.Id
			b, _ := a.Pack()
			return b
		}
		if e == nil && upstream != nil && (question.Qtype == dns.TypeAAAA || r.Light()) {
			if !r.Light() {
				r.rememberAAAA(host, upstream)
			}
			upstream.Id = q.Id
			b, _ := upstream.Pack()
			return b
		}
		if e == nil && upstream != nil {
			found, e = r.lookup(ctx, host)
			if e != nil && !r.cfg.FakeDNS && !r.requireV6(host) && !errors.Is(e, errConflictingDNS) {
				r.mu.Lock()
				if len(r.partial) > 4096 {
					r.partial = map[string]time.Time{}
				}
				for _, rr := range upstream.Answer {
					if a, ok := rr.(*dns.A); ok {
						r.partial[a.A.String()] = time.Now().Add(time.Duration(min(a.Hdr.Ttl, 60)) * time.Second)
					}
				}
				r.mu.Unlock()
				// Desktop DNS must remain usable when only the other record family
				// times out. Preserve the answer we actually obtained.
				upstream.Id = q.Id
				b, _ := upstream.Pack()
				return b
			}
		}
		if e != nil {
			log.Printf("DNS forwarding failed: %v", e)
			a.Rcode = dns.RcodeServerFailure
		} else {
			hdr := dns.RR_Header{Name: question.Name, Rrtype: question.Qtype, Class: dns.ClassINET, Ttl: uint32(found.TTL / time.Second)}
			if question.Qtype == dns.TypeA {
				if r.cfg.FakeDNS && len(found.V4)+len(found.V6) > 0 {
					ip, e := r.fakeIP(host)
					if e != nil {
						a.Rcode = dns.RcodeServerFailure
					} else {
						a.Answer = []dns.RR{&dns.A{Hdr: hdr, A: ip}}
					}
				} else {
					for _, ip := range found.V4 {
						a.Answer = append(a.Answer, &dns.A{Hdr: hdr, A: ip})
					}
				}
			} else {
				for _, ip := range found.V6 {
					a.Answer = append(a.Answer, &dns.AAAA{Hdr: hdr, AAAA: ip})
				}
			}
		}
	} else if !r.Light() && (question.Qtype == dns.TypeHTTPS || question.Qtype == dns.TypeSVCB) { // Avoid ECH/IP hints bypassing the domain-to-flow mapping.
	} else {
		v, e := r.query(ctx, host, question.Qtype)
		if e != nil {
			a.Rcode = dns.RcodeServerFailure
		} else {
			a = v
			a.Id = q.Id
		}
	}
	b, _ := a.Pack()
	return b
}
func (r *Router) dnsTCP(c net.Conn) {
	defer r.untrack(c)
	for {
		c.SetReadDeadline(time.Now().Add(30 * time.Second))
		var n uint16
		if binary.Read(c, binary.BigEndian, &n) != nil || n < 12 {
			return
		}
		b := make([]byte, n)
		if _, e := io.ReadFull(c, b); e != nil {
			return
		}
		ans := r.DNS(r.ctx, b)
		if len(ans) == 0 {
			return
		}
		if binary.Write(c, binary.BigEndian, uint16(len(ans))) != nil {
			return
		}
		if _, e := c.Write(ans); e != nil {
			return
		}
	}
}
func (r *Router) ServeDNS(address string) (func(), error) {
	udp, e := net.ListenPacket("udp", address)
	if e != nil {
		return nil, e
	}
	tcp, e := net.Listen("tcp", address)
	if e != nil {
		udp.Close()
		return nil, e
	}
	go func() {
		for {
			buf := make([]byte, 65535)
			n, from, e := udp.ReadFrom(buf)
			if e != nil {
				return
			}
			go func(b []byte, a net.Addr) {
				reply := r.DNS(r.ctx, b)
				if len(reply) > 0 {
					udp.WriteTo(reply, a)
				}
			}(buf[:n], from)
		}
	}()
	go func() {
		for {
			c, e := tcp.Accept()
			if e != nil {
				return
			}
			if r.track(c) {
				go r.dnsTCP(c)
			}
		}
	}()
	return func() { udp.Close(); tcp.Close() }, nil
}

// Return AAAA immediately, without inventing a negative A answer in the
// dual-stack cache. A and Resolve still use the complete dual-stack lookup.
func (r *Router) rememberAAAA(name string, m *dns.Msg) Result {
	path, _ := readPath(name, m, dns.TypeAAAA, false)
	result := path.result()
	if len(result.V6) == 0 || result.TTL == 0 {
		return result
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.reverse) > 8192 {
		r.reverse = map[string]reverseEntry{}
	}
	now := time.Now()
	// A fresh positive answer supersedes a previous no-AAAA decision.
	if entry, ok := r.cache[name]; ok && len(entry.result.V6) == 0 {
		delete(r.cache, name)
	}
	for _, ip := range result.V6 {
		key := ip.String()
		host := name
		if prev, ok := r.reverse[key]; ok && prev.until.After(now) && prev.host != host {
			host = ""
		}
		r.reverse[key] = reverseEntry{host, now.Add(result.TTL)}
	}
	return result
}
func (r *Router) forwardAddresses(ctx context.Context, host string) (Result, error) {
	if r.LookupOverride != nil || r.canFallback(host) || r.rule(host) == "ipv4" {
		return r.addresses(ctx, host)
	}
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if ip := net.ParseIP(name); ip != nil {
		name = r.domain(ip.String())
		if name == "" {
			return r.addresses(ctx, host)
		}
	}
	r.mu.Lock()
	entry, ok := r.cache[name]
	r.mu.Unlock()
	if ok && time.Now().Before(entry.until) {
		return entry.result, nil
	}
	a := r.queryRecords(ctx, name, dns.TypeAAAA)
	if a.err != nil {
		return Result{}, a.err
	}
	if a.conflict && r.blockConflict(name) {
		return Result{}, errConflictingDNS
	}
	result := r.rememberAAAA(name, a.msg)
	if len(result.V6) > 0 {
		return result, nil
	}
	if r.requireV6(name) {
		return Result{}, errNoV6
	}
	return r.lookup(ctx, name)
}
