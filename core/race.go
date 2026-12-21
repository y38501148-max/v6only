package v6core

import (
	"context"
	"errors"
	"net"
	"os"
	"time"
)

const (
	DefaultRacePorts = 6
	racePortBase     = 20000
	racePortEnd      = 32000
	racePortStep     = 8
	raceStagger      = 25 * time.Millisecond
)

// RaceConfig controls the primary public IPv6 TCP attempt. A nil config uses
// DefaultRacePorts. Ports 0 and 1 disable source-port racing.
type RaceConfig struct {
	Ports int `json:"ports"`
}

func (r *Router) canRace(ip net.IP) bool {
	return r.racePorts > 1 && r.DialOverride == nil &&
		ip.To4() == nil && ip.IsGlobalUnicast() && !ip.IsPrivate()
}

// raceDial adds at most five attempts to the primary address. Other DNS
// answers retain their existing single attempt and share the family deadline.
func (r *Router) raceDial(ctx context.Context, address string) (net.Conn, error) {
	return r.raceN(ctx, address, r.racePorts)
}
func (r *Router) raceN(ctx context.Context, address string, ports int) (net.Conn, error) {
	return r.racePortsFor(ctx, address, ports, true)
}

// Resolver dials share port allocation but do not train the application
// connection policy or change its counters.
func (r *Router) racePortsFor(ctx context.Context, address string, ports int, application bool) (net.Conn, error) {
	if application && r.cfg.Preferences.Racing != "always" && r.fast.Load() >= 8 {
		ports = min(ports, 2)
	}
	stagger := time.Duration(r.tuning.Load().Stagger) * time.Millisecond
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	window := (r.raceWindow.Add(1) - 1) % ((racePortEnd - racePortBase) / racePortStep)
	base := racePortBase + int(window)*racePortStep
	type result struct {
		port int
		conn net.Conn
		err  error
	}
	results := make(chan result)
	launch := func(port int) {
		go func() {
			if application {
				r.attempts.Add(1)
			}
			c, err := r.socketDial(ctx, "tcp6", address, port)
			var bindErr *os.SyscallError
			if errors.As(err, &bindErr) && bindErr.Syscall == "bind" {
				// The explicit port can already be in use or reserved by the OS.
				c, err = r.rawDial(ctx, "tcp6", address)
			}
			select {
			case results <- result{port, c, err}:
			case <-ctx.Done():
				if c != nil {
					c.Close()
				}
			}
		}()
	}

	launch(base)
	timer := time.NewTimer(stagger)
	defer timer.Stop()
	launched, failed := 1, 0
	var last error
	for failed < ports {
		select {
		case res := <-results:
			if res.err == nil {
				if !application {
					return res.conn, nil
				}
				if res.port == base {
					r.fast.Add(1)
				} else {
					r.fast.Store(0)
					r.rescued.Add(1)
				}
				return res.conn, nil
			}
			last = res.err
			failed++
		case <-timer.C:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			launch(base + launched)
			launched++
			if launched < ports {
				timer.Reset(stagger)
			}
		case <-ctx.Done():
			if application && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				r.fast.Store(0)
			}
			return nil, ctx.Err()
		}
	}
	if application {
		r.fast.Store(0)
	}
	return nil, last
}
