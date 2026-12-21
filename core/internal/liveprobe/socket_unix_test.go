//go:build !windows

package liveprobe

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestAAAALiveProbePrivateDirectoryAndRestart(t *testing.T) {
	addr := endpoint(t)
	dir := filepath.Dir(addr)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if l, err := listen(addr); err == nil {
		l.Close()
		t.Fatal("accepted open state dir")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name, err := socket(addr)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if l, err := listen(addr); err == nil {
		l.Close()
		t.Fatal("replaced unrelated file")
	}
	if b, err := os.ReadFile(name); err != nil || string(b) != "existing" {
		t.Fatal("file changed")
	}
	os.Remove(name)
	abandoned, err := net.Listen("unix", name)
	if err != nil {
		t.Fatal(err)
	}
	abandoned.(*net.UnixListener).SetUnlinkOnClose(false)
	abandoned.Close()
	l, err := listen(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if another, err := listen(addr); err == nil {
		another.Close()
		t.Fatal("replaced live socket")
	}
}
