//go:build syrepprof

package main

import (
	"net/http"
	_ "net/http/pprof" // registers /debug/pprof on the default mux
	"os"
)

// A syred built with -tags syrepprof serves net/http/pprof on $SYRED_PPROF_ADDR
// (loopback only by convention, e.g. 127.0.0.1:6061), for profiling a throwaway
// daemon's idle CPU. Release builds never include it.
func init() {
	if addr := os.Getenv("SYRED_PPROF_ADDR"); addr != "" {
		go func() { _ = http.ListenAndServe(addr, nil) }()
	}
}
