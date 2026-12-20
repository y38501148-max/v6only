//go:build android

package main

/*
#include <stdlib.h>
#include <android/log.h>
#cgo LDFLAGS: -llog
int protect_fd(int fd);
void core_failed(long long generation, char *message);
*/
import "C"
import (
	"context"
	"encoding/json"
	"fmt"
	core "github.com/y38501148-max/v6only/core"
	"golang.org/x/sys/unix"
	"log"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var mu sync.Mutex
var active *core.Tunnel
var traffic *core.TrafficStore

//export checkAppUpdate
func checkAppUpdate(current *C.char) *C.char {
	info, err := core.CheckUpdate(context.Background(), C.GoString(current), "android")
	var value any = info
	if err != nil {
		value = map[string]string{"error": err.Error()}
	}
	b, _ := json.Marshal(value)
	return C.CString(string(b))
}

type androidLogger struct{}

func (androidLogger) Write(p []byte) (int, error) {
	msg := C.CString(string(p))
	tag := C.CString("v6core")
	C.__android_log_write(C.ANDROID_LOG_ERROR, tag, msg)
	C.free(unsafe.Pointer(msg))
	C.free(unsafe.Pointer(tag))
	return len(p), nil
}

//export startCore
func startCore(fd C.int, config *C.char) *C.char {
	log.SetOutput(androidLogger{})
	mu.Lock()
	defer mu.Unlock()
	if active != nil {
		return C.CString("core already running")
	}
	var cfg core.Config
	if e := json.Unmarshal([]byte(C.GoString(config)), &cfg); e != nil {
		return C.CString(e.Error())
	}
	if err := cfg.Preferences.Validate(); err != nil {
		return C.CString(err.Error())
	}
	copyFD, e := unix.Dup(int(fd))
	if e != nil {
		return C.CString(e.Error())
	}
	r := core.New(cfg, func(n, a string, raw syscall.RawConn) error {
		var protected bool
		e := raw.Control(func(fd uintptr) { protected = C.protect_fd(C.int(fd)) != 0 })
		if e != nil {
			return e
		}
		if !protected {
			return fmt.Errorf("cannot protect/bind physical socket")
		}
		return nil
	})
	if cfg.StatsDB != "" {
		traffic, e = core.OpenTraffic(cfg.StatsDB)
		if e != nil {
			unix.Close(copyFD)
			r.Close()
			return C.CString(e.Error())
		}
		r.Traffic = traffic
	}
	t, e := r.StartDevice(strconv.Itoa(copyFD), copyFD)
	if e != nil {
		r.Close()
		if traffic != nil {
			traffic.Close()
			traffic = nil
		}
		return C.CString(e.Error())
	}
	active = t
	r.WatchTuning(cfg.StatsDB)
	go func() {
		if e, ok := <-r.WatchDataPlane(); ok {
			message := C.CString(e.Error())
			C.core_failed(C.longlong(cfg.Generation), message)
			C.free(unsafe.Pointer(message))
		}
	}()
	return C.CString("")
}

//export stopCore
func stopCore() {
	mu.Lock()
	defer mu.Unlock()
	if active != nil {
		active.Close()
		active = nil
	}
	if traffic != nil {
		traffic.Close()
		traffic = nil
	}
}

//export coreStats
func coreStats(path *C.char, from, to C.longlong) *C.char {
	mu.Lock()
	store := traffic
	mu.Unlock()
	if store != nil {
		_ = store.Flush()
	}
	report, e := core.ReadTraffic(C.GoString(path), int64(from), int64(to))
	if e != nil {
		return C.CString(`{"error":"` + "暂无记录" + `"}`)
	}
	b, _ := json.Marshal(report)
	return C.CString(string(b))
}

//export coreFlows
func coreFlows() *C.char {
	mu.Lock()
	defer mu.Unlock()
	if active == nil {
		return C.CString("[]")
	}
	return C.CString(active.Router.JSONFlows(""))
}

//export coreTools
func coreTools(command, value *C.char) *C.char {
	input := C.GoString(value)
	mu.Lock()
	t := active
	mu.Unlock()
	result := map[string]any{}
	var err error
	switch C.GoString(command) {
	case "validate":
		var p core.Preferences
		if err = json.Unmarshal([]byte(input), &p); err == nil {
			err = p.Validate()
		}
	case "summary":
		var s core.Summary
		s, err = core.ReadSummary(input, time.Now())
		result["summary"] = s
		if t != nil {
			result["metrics"] = t.Router.Metrics()
		}
	case "probe":
		if t == nil {
			return C.CString(`{"error":"请先开启服务"}`)
		}
		result, err = t.Router.Probe(context.Background(), input, "HEAD")
	}
	if err != nil {
		result["error"] = err.Error()
	}
	b, _ := json.Marshal(result)
	return C.CString(string(b))
}
func main() {}
