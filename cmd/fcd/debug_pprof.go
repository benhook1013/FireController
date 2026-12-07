package main

import (
	"net"
	"net/http"
	"net/http/pprof"
	"time"
)

// startLoopbackProfiler serves Go runtime profiles on the pod's loopback only,
// reachable through kubectl port-forward by an operator. It lets an operator
// see which goroutines hold SQLite reader connections during a pool spike.
// Failure to listen is ignored: profiling is never required to serve.
func startLoopbackProfiler() {
	listener, err := net.Listen("tcp", "127.0.0.1:6060")
	if err != nil {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
}
