//go:build !windows

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	core "github.com/y38501148-max/v6only/core"
	"github.com/y38501148-max/v6only/core/internal/liveprobe"
	"github.com/y38501148-max/v6only/core/internal/physical"
)

const lib = "/usr/local/lib/v6only"
const database = "/var/db/v6only/traffic.sqlite"

type Request struct {
	Action        string            `json:"action"`
	From          int64             `json:"from"`
	To            int64             `json:"to"`
	URL           string            `json:"url"`
	Preferences   *core.Preferences `json:"preferences"`
	AllowFallback bool              `json:"allow_fallback"`
}

var operation sync.Mutex

func command(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Second)
	defer cancel()
	b, e := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput()
	return string(b), e
}
func tail(path string, n int) string {
	f, e := os.Open(path)
	if e != nil {
		return ""
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil {
		return ""
	}
	if info.Size() > 32768 {
		f.Seek(-32768, io.SeekEnd)
	}
	b, _ := io.ReadAll(io.LimitReader(f, 32768))
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
func status() any {
	h := localJSON("/health")
	_, suspended := os.Stat("/var/run/v6only.suspend")
	_, marked := os.Stat("/var/run/v6only.active")
	watch, _ := command("/bin/launchctl", "print", "system/edu.buaa.v6only-watch")
	valid := false
	if h != nil && marked == nil {
		_, e := command("/bin/bash", lib+"/v6ctl.sh", "status")
		valid = e == nil
	}
	proxy, _ := command("/usr/sbin/networksetup", "-getwebproxy", "Wi-Fi")
	secure, _ := command("/usr/sbin/networksetup", "-getsecurewebproxy", "Wi-Fi")
	ipv6, _ := command("/sbin/ifconfig", "en0", "inet6")
	logs := "控制器：\n" + tail("/var/log/v6only.log", 16) + "\n\n转发核心：\n" + tail("/var/db/v6only/core.log", 24)
	pac, _ := command("/usr/sbin/networksetup", "-getautoproxyurl", "Wi-Fi")
	socks, _ := command("/usr/sbin/networksetup", "-getsocksfirewallproxy", "Wi-Fi")
	return map[string]any{"installed": true, "enabled": valid, "suspended": suspended == nil, "health": h, "watcher_running": strings.Contains(watch, "state = running"), "ipv6_interface": ipv6, "proxy": proxy + secure + socks, "pac": pac, "flows": localJSON("/flows"), "logs": logs, "policy": policy(), "version": "2.3.0", "allow_ipv4_fallback": fallbackEnabled()}
}
func chatProxyEndpoint() string {
	proxy, _ := command("/usr/sbin/networksetup", "-getwebproxy", "Wi-Fi")
	if strings.Contains(proxy, "Enabled: Yes") && strings.Contains(proxy, "Server: ::1") && strings.Contains(proxy, "Port: 7890") {
		return "[::1]:7890"
	}
	return "127.0.0.1:7890"
}
func diagnose(raw string) any {
	if out, ok := liveprobe.Try(database, raw); ok {
		return out
	}
	prefs, err := core.LoadPreferences(settingsPath(database))
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	i, e := net.InterfaceByName("en0")
	if e != nil {
		return map[string]any{"error": e.Error()}
	}
	r := core.New(core.Config{Preferences: prefs, Profile: "campus", NeteaseIPv6: true, ChatGPTProxy: chatProxyEndpoint(), DNS: []string{"202.112.128.50", "202.112.128.51"}, IPv6DNS: []string{"2400:3200::1", "2400:3200:baba::1", "223.5.5.5", "223.6.6.6"}, Interface: "en0", AllowIPv4Fallback: fallbackEnabled()}, physical.Control(i))
	defer r.Close()
	r.LoadTuning(database)
	out, _ := r.Probe(ctx, raw, "HEAD")
	out["dns_scope"] = "standalone"
	return out
}
func policy() string {
	if fallbackEnabled() {
		return "ipv6-preferred-with-ipv4-fallback"
	}
	return "ipv6-only-unless-no-aaaa"
}
func fallbackEnabled() bool {
	_, err := os.Stat(filepath.Join("/var/db/v6only", "allow-ipv4-fallback.flag"))
	return err == nil
}
func handle(q Request) (any, error) {
	switch q.Action {
	case "save_preferences":
		return savePreferences(database, q.Preferences, func() error {
			out, e := command("/bin/bash", lib+"/v6ctl.sh", "policy-changed")
			if e != nil {
				return fmt.Errorf("%s: %w", out, e)
			}
			return nil
		})
	case "status":
		return status(), nil
	case "enable", "disable":
		if !operation.TryLock() {
			return nil, errBusy
		}
		defer operation.Unlock()
		arg := "on"
		if q.Action == "disable" {
			arg = "off"
		}
		out, e := command("/bin/bash", lib+"/v6ctl.sh", arg)
		if log, e2 := os.OpenFile("/var/log/v6only.log", os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0644); e2 == nil {
			fmt.Fprintf(log, "%s desktop %s: %s\n", time.Now().Format(time.RFC3339), q.Action, out)
			log.Close()
		}
		if e != nil {
			return nil, fmt.Errorf("%s: %w", out, e)
		}
		return map[string]any{"message": out, "status": status()}, nil
	case "set_fallback":
		return withOperation(&operation, func() (any, error) {
			action := "fallback-off"
			if q.AllowFallback {
				action = "fallback-on"
			}
			out, e := command("/bin/bash", lib+"/v6ctl.sh", action)
			if e != nil {
				return nil, fmt.Errorf("%s: %w", out, e)
			}
			return status(), nil
		})
	case "preferences":
		return core.LoadPreferences(settingsPath(database))
	case "summary":
		return core.ReadSummary(database, time.Now())
	case "pulse":
		return map[string]any{"health": localJSON("/health"), "flows": localJSON("/flows")}, nil
	case "stats":
		if q.To == 0 {
			q.To = time.Now().Unix() + 1
		}
		return core.ReadTraffic(database, q.From, q.To)
	case "diagnose":
		return diagnose(q.URL), nil
	default:
		return nil, fmt.Errorf("unknown action")
	}
}
func main() {
	uid := flag.Int("uid", -1, "authorized desktop user")
	sock := flag.String("socket", "/var/run/v6only-desktop.sock", "local socket")
	probe := flag.String("diagnose", "", "standalone diagnostic")
	flag.Parse()
	if *probe != "" {
		json.NewEncoder(os.Stdout).Encode(diagnose(*probe))
		return
	}
	if os.Geteuid() != 0 || *uid < 0 {
		fmt.Fprintln(os.Stderr, "service requires root and desktop UID")
		os.Exit(1)
	}
	os.Remove(*sock)
	l, e := net.Listen("unix", *sock)
	if e != nil {
		panic(e)
	}
	defer l.Close()
	defer os.Remove(*sock)
	os.Chmod(*sock, 0600)
	os.Chown(*sock, *uid, -1)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
	go func() { <-sig; l.Close() }()
	for {
		c, e := l.Accept()
		if e != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			c.SetReadDeadline(time.Now().Add(5 * time.Second))
			s := bufio.NewScanner(io.LimitReader(c, 16384))
			if !s.Scan() {
				return
			}
			var req Request
			if json.Unmarshal(s.Bytes(), &req) != nil {
				return
			}
			c.SetReadDeadline(time.Time{})
			c.SetWriteDeadline(time.Now().Add(85 * time.Second))
			data, e := handle(req)
			response := map[string]any{"ok": e == nil, "data": data}
			if e != nil {
				response["error"] = e.Error()
			}
			json.NewEncoder(c).Encode(response)
		}(c)
	}
}
