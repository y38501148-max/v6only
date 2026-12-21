package v6core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Preferences are supplied by local UI only. A blank profile inherits the global switch.
type Preferences struct {
	Campus string `json:"campus"`
	Other  string `json:"other"`
	Mobile string `json:"mobile"`
	Racing string `json:"racing"`
	DoH    bool   `json:"doh"`
	Hot    bool   `json:"hot"`
	Budget int64  `json:"budget_mib"`
	Rules  string `json:"rules"`
}

func (p Preferences) parseRules() (map[string]string, error) {
	if p.Budget < 0 || p.Budget > 10485760 || len(p.Rules) > 4096 {
		return nil, errors.New("流量预算或规则长度超出范围")
	}
	for _, mode := range []string{p.Campus, p.Other, p.Mobile} {
		switch mode {
		case "", "strict", "fallback", "dns":
		default:
			return nil, errors.New("无效的网络模式")
		}
	}
	switch p.Racing {
	case "", "auto", "always", "off":
	default:
		return nil, errors.New("无效的竞速设置")
	}
	rules := map[string]string{}
	for i, line := range strings.Split(strings.ToLower(p.Rules), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		bad := fmt.Errorf("第 %d 行需要域名和 strict、ipv6、fallback 或 ipv4，域名不能重复", i+1)
		if len(f) != 2 || (f[1] != "strict" && f[1] != "ipv6" && f[1] != "fallback" && f[1] != "ipv4") {
			return nil, bad
		}
		name := strings.TrimSuffix(f[0], ".")
		if !validHost(name) || net.ParseIP(name) != nil || rules[name] != "" {
			return nil, bad
		}
		for _, part := range strings.Split(name, ".") {
			if len(part) == 0 || len(part) > 63 || part[0] == '-' || part[len(part)-1] == '-' {
				return nil, bad
			}
		}
		rules[name] = f[1]
	}
	return rules, nil
}
func (p Preferences) Validate() error { _, e := p.parseRules(); return e }
func (p Preferences) Mode(profile string) string {
	switch profile {
	case "campus":
		return p.Campus
	case "mobile":
		return p.Mobile
	default:
		return p.Other
	}
}
func LoadPreferences(path string) (p Preferences, err error) {
	b, e := os.ReadFile(path)
	if os.IsNotExist(e) {
		return p, nil
	}
	if e != nil {
		return p, e
	}
	if e = json.Unmarshal(b, &p); e != nil {
		return p, e
	}
	return p, p.Validate()
}
func (p Preferences) Save(path string) error {
	if err := p.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return writeAtomic(path, b)
}
func writeAtomic(path string, b []byte) error {
	dir := filepath.Dir(path)
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".v6only-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
func (r *Router) rule(host string) string {
	if len(r.rules) == 0 {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil {
		host = r.domain(ip.String())
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for host != "" {
		if mode := r.rules[host]; mode != "" {
			return mode
		}
		_, host, _ = strings.Cut(host, ".")
	}
	return ""
}
func (r *Router) canFallback(host string) bool {
	switch r.rule(host) {
	case "strict", "ipv6":
		return false
	case "fallback":
		return true
	}
	return r.cfg.AllowIPv4Fallback
}
func (r *Router) Light() bool    { return r.cfg.Preferences.Mode(r.cfg.Profile) == "dns" }
func (r *Router) Fallback() bool { return r.cfg.AllowIPv4Fallback }

// Preserve the existing 2.2.0 no-IPv4 promise. DNS discovery has no site list.
const downloadHost = "sppkgprod.happyelement.com.cn"

func (r *Router) pinnedV6(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		host = r.domain(ip.String())
	}
	return dnsName(host) == downloadHost || r.rule(host) == "ipv6"
}
func (r *Router) requireV6(host string) bool {
	return !r.Light() && !r.canFallback(host) && r.rule(host) != "ipv4" && (r.pinnedV6(host) || r.recentIPv6(host))
}

func (r *Router) blockConflict(host string) bool {
	return !r.Light() && !r.canFallback(host) && r.rule(host) != "ipv4"
}

func (r *Router) v4Reason(host string, result Result) string {
	if r.rule(host) == "ipv4" {
		return "rule_ipv4"
	}
	if result.conflict {
		return "dns_conflict"
	}
	if result.partial {
		return "dns_partial"
	}
	ip := net.ParseIP(host)
	if ip == nil || r.domain(ip.String()) != "" {
		return "no_aaaa"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.partial[ip.String()].After(time.Now()) {
		return "dns_unknown"
	}
	if entry, ok := r.reverse[ip.String()]; ok {
		if !entry.until.After(time.Now()) {
			return "mapping_expired"
		}
		if entry.host == "" {
			return "shared_ip"
		}
	}
	return "literal_ipv4"
}
