package v6core

import (
	"os"
	"path/filepath"
	"testing"
)

// A 2.2.0 installation may still have the first valid revision on disk.
const originalTuning = `{"data":"{\"revision\":1,\"stagger_ms\":25,\"alternate_ms\":220,\"retry_seconds\":20}","signature":"WioHS1GS0aWe1/a5Dzwyz8D1gm2AlIBdw51iXuTHkLpTcLQGAP3jYN8lWoCB3CfKxNSGdoBqKOjg1IOVy9PyDw=="}`

func TestSignedDNSUpdateAndProbeSettings(t *testing.T) {
	b, err := os.ReadFile("../updates/tuning-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	current, err := verifyTuning(b)
	if err != nil || current.Revision < 2 || current.Hedge < 20 || current.Hedge > 200 {
		t.Fatal(current, err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "tuning-v1.json")
	settings := filepath.Join(dir, "preferences.json")
	store := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := New(Config{Preferences: Preferences{Hot: true}}, nil)
	defer r.Close()
	store([]byte(originalTuning))
	r.LoadTuning(settings)
	if v := r.tuning.Load(); v.Revision != 1 || v.Hedge != 80 {
		t.Fatal(v)
	}
	store(b)
	r.LoadTuning(settings)
	if *r.tuning.Load() != current {
		t.Fatal(r.tuning.Load())
	}
	optOut := New(Config{}, nil)
	defer optOut.Close()
	optOut.LoadTuning(settings)
	if optOut.tuning.Load().Revision != 0 {
		t.Fatal("disabled online updates loaded")
	}
	for _, old := range [][]byte{[]byte(originalTuning), []byte("invalid")} {
		store(old)
		r.LoadTuning(settings)
		if *r.tuning.Load() != current {
			t.Fatal("stale or invalid data replaced the current settings")
		}
	}
}
