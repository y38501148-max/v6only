package v6core

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const tuningKey = "11BMqz_WbtyLbF5CwxJFbLwkUdqXNTva_yI8MwDVdRE"
const tuningURL = "https://raw.githubusercontent.com/y38501148-max/v6only/main/updates/tuning-v1.json"

type Tuning struct {
	Revision  int `json:"revision"`
	Stagger   int `json:"stagger_ms"`
	Alternate int `json:"alternate_ms"`
	Retry     int `json:"retry_seconds"`
}

func verifyTuning(b []byte) (Tuning, error) {
	var envelope struct{ Data, Signature string }
	var t Tuning
	bad := errors.New("invalid tuning update")
	if len(b) > 2048 || json.Unmarshal(b, &envelope) != nil {
		return t, bad
	}
	key, _ := base64.RawURLEncoding.DecodeString(tuningKey)
	sig, e := base64.StdEncoding.DecodeString(envelope.Signature)
	if e != nil || !ed25519.Verify(key, []byte(envelope.Data), sig) {
		return t, bad
	}
	if json.Unmarshal([]byte(envelope.Data), &t) != nil || t.Revision < 1 || t.Stagger < 15 || t.Stagger > 150 || t.Alternate < 100 || t.Alternate > 600 || t.Retry < 5 || t.Retry > 120 {
		return Tuning{}, bad
	}
	return t, nil
}

// Only numerical timings can change in a running router. Existing sockets are left alone.
func (r *Router) WatchTuning(database string) {
	if !r.cfg.Preferences.Hot || database == "" {
		return
	}
	path := filepath.Join(filepath.Dir(database), "tuning-v1.json")
	if b, e := os.ReadFile(path); e == nil {
		if t, e := verifyTuning(b); e == nil {
			r.tuning.Store(&t)
		}
	}
	go func() {
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-timer.C:
				if r.updateTuning(r.ctx, path) != nil {
					timer.Reset(30 * time.Minute)
				} else {
					timer.Reset(6 * time.Hour)
				}
			}
		}
	}()
}
func (r *Router) updateTuning(ctx context.Context, path string) error {
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, "GET", tuningURL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New(resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2049))
	if err != nil {
		return err
	}
	t, err := verifyTuning(b)
	if err != nil {
		return err
	}
	if t.Revision <= r.tuning.Load().Revision {
		return nil
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = writeAtomic(path, b); err != nil {
		return err
	}
	r.tuning.Store(&t)
	return nil
}
