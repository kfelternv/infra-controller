// Package metrics counts and times the gRPC and REST calls nico-go serves
// and writes them in the Prometheus text format.
package metrics

import (
	"context"
	"fmt"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

type series struct {
	count atomic.Uint64
	nanos atomic.Uint64
	fails atomic.Uint64
}

// Registry holds one series per call name.
type Registry struct {
	calls sync.Map // name -> *series
}

// Observe records one call.
func (r *Registry) Observe(name string, took time.Duration, failed bool) {
	v, ok := r.calls.Load(name)
	if !ok {
		v, _ = r.calls.LoadOrStore(name, &series{})
	}
	s := v.(*series)
	s.count.Add(1)
	s.nanos.Add(uint64(took))
	if failed {
		s.fails.Add(1)
	}
}

// UnaryInterceptor records every unary gRPC call.
func (r *Registry) UnaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	start := time.Now()
	resp, err := handler(ctx, req)
	r.Observe(info.FullMethod, time.Since(start), status.Code(err) != 0)
	return resp, err
}

// Write writes every series, followed by extra lines.
func (r *Registry) Write(w io.Writer, gauges map[string]float64) {
	var names []string
	r.calls.Range(func(k, _ any) bool {
		names = append(names, k.(string))
		return true
	})
	sort.Strings(names)
	fmt.Fprintln(w, "# TYPE nico_go_calls_total counter")
	fmt.Fprintln(w, "# TYPE nico_go_call_failures_total counter")
	fmt.Fprintln(w, "# TYPE nico_go_call_seconds_total counter")
	for _, name := range names {
		v, _ := r.calls.Load(name)
		s := v.(*series)
		fmt.Fprintf(w, "nico_go_calls_total{call=%q} %d\n", name, s.count.Load())
		fmt.Fprintf(w, "nico_go_call_failures_total{call=%q} %d\n", name, s.fails.Load())
		fmt.Fprintf(w, "nico_go_call_seconds_total{call=%q} %g\n", name, float64(s.nanos.Load())/1e9)
	}
	var keys []string
	for k := range gauges {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "%s %g\n", k, gauges[k])
	}
}
