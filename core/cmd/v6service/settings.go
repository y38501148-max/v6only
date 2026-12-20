package main

import (
	"encoding/json"
	"fmt"
	core "github.com/y38501148-max/v6only/core"
	"io"
	"net/http"
	"path/filepath"
	"time"
)

func settingsPath(database string) string {
	return filepath.Join(filepath.Dir(database), "preferences.json")
}
func savePreferences(database string, p *core.Preferences, reload func() error) (any, error) {
	if p == nil {
		return nil, fmt.Errorf("缺少设置")
	}
	return withOperation(&operation, func() (any, error) {
		path := settingsPath(database)
		old, e := core.LoadPreferences(path)
		if e != nil {
			return nil, e
		}
		if e = p.Save(path); e != nil {
			return nil, e
		}
		oldBudget := old.Budget
		old.Budget = p.Budget
		if old != *p {
			old.Budget = oldBudget
			if e = reload(); e != nil {
				if err := old.Save(path); err != nil {
					return nil, fmt.Errorf("%v，设置恢复失败 %w", e, err)
				}
				return nil, e
			}
		}
		return p, nil
	})
}

var serviceClient = &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func localJSON(path string) any {
	res, e := serviceClient.Get("http://127.0.0.1:17890" + path)
	if e != nil {
		return nil
	}
	defer res.Body.Close()
	var v any
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&v) != nil {
		return nil
	}
	return v
}
