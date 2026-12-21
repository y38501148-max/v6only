//go:build !windows

package liveprobe

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const method = "HEAD"

func socket(database string) (string, error) {
	dir := filepath.Dir(database)
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return "", os.ErrPermission
	}
	return filepath.Join(dir, "probe.sock"), nil
}

func listen(database string) (net.Listener, error) {
	name, err := socket(database)
	if err != nil {
		return nil, err
	}
	l, err := net.Listen("unix", name)
	if errors.Is(err, syscall.EADDRINUSE) {
		// Only reclaim an abandoned socket in our private state directory.
		old, e := os.Lstat(name)
		if e != nil || old.Mode()&os.ModeSocket == 0 {
			return nil, err
		}
		c, e := net.DialTimeout("unix", name, 200*time.Millisecond)
		if e == nil {
			c.Close()
			return nil, err
		}
		if !errors.Is(e, syscall.ECONNREFUSED) || os.Remove(name) != nil {
			return nil, err
		}
		l, err = net.Listen("unix", name)
	}
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(name, 0600); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func dial(ctx context.Context, database string) (net.Conn, error) {
	name, err := socket(database)
	if err != nil {
		return nil, err
	}
	return (&net.Dialer{}).DialContext(ctx, "unix", name)
}
