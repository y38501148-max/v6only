package liveprobe

import (
	"context"
	"fmt"
	"hash/fnv"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const method = "GET"

func pipeName(database string) string {
	h := fnv.New64a()
	h.Write([]byte(strings.ToLower(filepath.Clean(database))))
	return fmt.Sprintf(`\\.\pipe\v6only-probe-%x`, h.Sum64())
}

func listen(database string) (net.Listener, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	// go-winio rejects remote pipe clients. Restrict local access to the
	// core process account (LocalSystem for the installed service).
	return winio.ListenPipe(pipeName(database), &winio.PipeConfig{
		SecurityDescriptor: "D:P(A;;GA;;;" + user.User.Sid.String() + ")",
		InputBufferSize:    16384, OutputBufferSize: 65536,
	})
}

func dial(ctx context.Context, database string) (net.Conn, error) {
	c, err := winio.DialPipeContext(ctx, pipeName(database))
	if err != nil {
		return nil, err
	}
	// Do not send the URL to a pipe pre-created by another user.
	if !sameUser(c) {
		c.Close()
		return nil, os.ErrPermission
	}
	return c, nil
}

func sameUser(c net.Conn) bool {
	pipe, ok := c.(interface{ Fd() uintptr })
	if !ok {
		return false
	}
	var pid uint32
	if windows.GetNamedPipeServerProcessId(windows.Handle(pipe.Fd()), &pid) != nil {
		return false
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return false
	}
	defer token.Close()
	server, err := token.GetTokenUser()
	if err != nil {
		return false
	}
	client, err := windows.GetCurrentProcessToken().GetTokenUser()
	return err == nil && client.User.Sid.Equals(server.User.Sid)
}
