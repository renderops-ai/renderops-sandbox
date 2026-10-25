package main

// Opt-in Go profiling for load tests. With WORKER_PPROF_ADDR set (for example
// 127.0.0.1:6060) the worker serves the Go runtime's profiles on that address:
// where every goroutine is, where goroutines block, which locks they wait on, and
// CPU. Unset (the default) nothing starts.
//
// Profiles show the worker's internals, so the address must be a loopback IP: a
// typo can't put them on the network. It uses runtime/pprof, not net/http/pprof,
// whose import registers handlers on http.DefaultServeMux.

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"
)

// profilerAddr checks a WORKER_PPROF_ADDR value: a loopback IP literal and a port.
func profilerAddr(v string) (string, error) {
	host, port, err := net.SplitHostPort(v)
	if err != nil {
		return "", fmt.Errorf("WORKER_PPROF_ADDR=%q: %w", v, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return "", fmt.Errorf("WORKER_PPROF_ADDR=%q: want a loopback IP such as 127.0.0.1", v)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return "", fmt.Errorf("WORKER_PPROF_ADDR=%q: want a port from 1 to 65535", v)
	}
	return net.JoinHostPort(host, port), nil
}

// startProfiler serves profiles on WORKER_PPROF_ADDR when it is set. It never
// stops the worker: a bad address or a failed listen is logged and profiling
// stays off.
func startProfiler() {
	v := strings.TrimSpace(os.Getenv("WORKER_PPROF_ADDR"))
	if v == "" {
		return
	}
	addr, err := profilerAddr(v)
	if err != nil {
		slog.Error("profiler not started", "component", "worker", "err", err)
		return
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		slog.Error("profiler not started", "component", "worker", "addr", addr, "err", err)
		return
	}
	// Sample where goroutines block (about one event per 10 µs spent blocked) and
	// wait on mutexes (one in 100). Both cost a little, so only while profiling.
	runtime.SetBlockProfileRate(10_000)
	runtime.SetMutexProfileFraction(100)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/cpu", serveCPUProfile)
	mux.HandleFunc("GET /debug/pprof/{profile}", serveProfile)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		slog.Warn("profiler listening: for load tests only", "component", "worker", "addr", ln.Addr().String())
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			slog.Error("profiler stopped", "component", "worker", "err", err)
		}
	}()
}

// serveProfile writes one of the runtime's named profiles (goroutine, block,
// mutex, heap, allocs, threadcreate). ?debug=1 or ?debug=2 gives text, as in
// runtime/pprof; anything else gives the binary format go tool pprof reads.
func serveProfile(w http.ResponseWriter, r *http.Request) {
	p := pprof.Lookup(r.PathValue("profile"))
	if p == nil {
		http.Error(w, "unknown profile", http.StatusNotFound)
		return
	}
	debug, err := strconv.Atoi(r.URL.Query().Get("debug"))
	if err != nil {
		debug = 0 // no or bad ?debug= means the binary format
	}
	if debug > 0 {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if err := p.WriteTo(w, debug); err != nil {
		slog.Warn("write profile", "component", "worker", "profile", p.Name(), "err", err)
	}
}

// serveCPUProfile records CPU for ?seconds= (default 5, at most 60). Only one
// CPU profile can run at a time.
func serveCPUProfile(w http.ResponseWriter, r *http.Request) {
	secs, err := strconv.Atoi(r.URL.Query().Get("seconds"))
	if err != nil || secs < 1 {
		secs = 5
	}
	secs = min(secs, 60)
	w.Header().Set("Content-Type", "application/octet-stream")
	if err := pprof.StartCPUProfile(w); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	select {
	case <-time.After(time.Duration(secs) * time.Second):
	case <-r.Context().Done():
	}
	pprof.StopCPUProfile()
}
