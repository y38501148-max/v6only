// Package liveprobe connects the desktop service to its running core. Only
// the service identity can submit a URL. Clients cannot insert DNS records,
// override policy, supply request headers, or retrieve response bodies.
package liveprobe

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"time"
)

type Probe func(context.Context, string, string) (map[string]any, error)

func Serve(database string, probe Probe) (func(), error) {
	l, err := listen(database)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	slots := make(chan struct{}, 4)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
				go func() {
					defer func() { <-slots }()
					defer c.Close()
					stop := context.AfterFunc(ctx, func() { c.Close() })
					defer stop()
					serve(ctx, c, probe)
				}()
			default:
				c.Close()
			}
		}
	}()
	return func() { cancel(); l.Close() }, nil
}

func serve(ctx context.Context, c net.Conn, probe Probe) {
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var raw string
	if json.NewDecoder(io.LimitReader(c, 16384)).Decode(&raw) != nil {
		return
	}
	c.SetWriteDeadline(time.Now().Add(27 * time.Second))
	out, err := probe(ctx, raw, method)
	if out == nil {
		out = map[string]any{}
	}
	if err != nil {
		out["error"] = err.Error()
	}
	out["dns_scope"] = "live"
	json.NewEncoder(c).Encode(out)
}

// A stopped or older core has no endpoint. Only fall back before sending a
// request; an interrupted probe must never generate a second origin request.
func Try(database, raw string) (map[string]any, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	c, err := dial(ctx, database)
	if err != nil {
		return nil, false
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(28 * time.Second))
	var out map[string]any
	if json.NewEncoder(c).Encode(raw) != nil ||
		json.NewDecoder(io.LimitReader(c, 1<<20)).Decode(&out) != nil || out["dns_scope"] != "live" {
		return map[string]any{"dns_scope": "live", "error": "转发核心未完成检测，请稍后重试"}, true
	}
	return out, true
}
