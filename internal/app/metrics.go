package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/euskadi31/baremetal/internal/controller"
)

// WriteMetrics renders controller status in the Prometheus text exposition
// format. Labels are limited to pool, node and state so cardinality stays
// bounded regardless of how many runners come and go.
func WriteMetrics(w io.Writer, st controller.Status) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }

	p("# HELP baremetal_info Build information.")
	p("# TYPE baremetal_info gauge")
	p("baremetal_info{version=%q} 1", st.Version)

	p("# HELP baremetal_pool_assigned_jobs Jobs GitHub reports as assigned to the pool (the scaling demand signal).")
	p("# TYPE baremetal_pool_assigned_jobs gauge")
	p("# HELP baremetal_pool_desired_runners Runners the pool should have.")
	p("# TYPE baremetal_pool_desired_runners gauge")
	p("# HELP baremetal_pool_runners Runners in the pool by state.")
	p("# TYPE baremetal_pool_runners gauge")
	p("# HELP baremetal_pool_capacity Runners the pool's eligible nodes accept right now (each node decides its share).")
	p("# TYPE baremetal_pool_capacity gauge")
	p("# HELP baremetal_pool_github_connected 1 when the GitHub message session is healthy.")
	p("# TYPE baremetal_pool_github_connected gauge")

	for _, pl := range st.Pools {
		p("baremetal_pool_assigned_jobs{pool=%q} %d", pl.Name, pl.AssignedJobs)
		p("baremetal_pool_desired_runners{pool=%q} %d", pl.Name, pl.Desired)
		p("baremetal_pool_capacity{pool=%q} %d", pl.Name, pl.Capacity)
		p("baremetal_pool_github_connected{pool=%q} %d", pl.Name, b2i(pl.GitHubConnected))

		for state, n := range map[string]int{"starting": pl.Starting, "idle": pl.Idle, "running": pl.Running, "stopping": pl.Stopping} {
			p("baremetal_pool_runners{pool=%q,state=%q} %d", pl.Name, state, n)
		}
	}

	p("# HELP baremetal_node_connected 1 when the node is connected and healthy.")
	p("# TYPE baremetal_node_connected gauge")
	p("# HELP baremetal_node_draining 1 when the node is draining.")
	p("# TYPE baremetal_node_draining gauge")
	p("# HELP baremetal_node_runners Runners placed on the node.")
	p("# TYPE baremetal_node_runners gauge")
	p("# HELP baremetal_node_cpu_millicores CPU in millicores by kind (capacity, reserved).")
	p("# TYPE baremetal_node_cpu_millicores gauge")
	p("# HELP baremetal_node_memory_bytes Memory by kind (capacity, reserved).")
	p("# TYPE baremetal_node_memory_bytes gauge")
	p("# HELP baremetal_node_disk_bytes Disk by kind (capacity, reserved).")
	p("# TYPE baremetal_node_disk_bytes gauge")

	for _, n := range st.Nodes {
		p("baremetal_node_connected{node=%q} %d", n.Name, b2i(n.Connected))
		p("baremetal_node_draining{node=%q} %d", n.Name, b2i(n.Draining))
		p("baremetal_node_runners{node=%q} %d", n.Name, n.Runners)
		p("baremetal_node_cpu_millicores{node=%q,kind=\"capacity\"} %d", n.Name, n.Capacity.CPU)
		p("baremetal_node_cpu_millicores{node=%q,kind=\"reserved\"} %d", n.Name, n.Reserved.CPU)
		p("baremetal_node_memory_bytes{node=%q,kind=\"capacity\"} %d", n.Name, n.Capacity.Memory)
		p("baremetal_node_memory_bytes{node=%q,kind=\"reserved\"} %d", n.Name, n.Reserved.Memory)
		p("baremetal_node_disk_bytes{node=%q,kind=\"capacity\"} %d", n.Name, n.Capacity.Disk)
		p("baremetal_node_disk_bytes{node=%q,kind=\"reserved\"} %d", n.Name, n.Reserved.Disk)
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}

	return 0
}

// MetricsHandler serves /metrics from a status source.
func MetricsHandler(status func() controller.Status) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		WriteMetrics(w, status())
	})

	return mux
}

// ServeMetrics serves Prometheus metrics on addr until ctx ends. The endpoint
// is unauthenticated: bind it to loopback (the default advice) or put it behind
// a reverse proxy. It returns the bound address through ready.
func ServeMetrics(ctx context.Context, addr string, status func() controller.Status, log *slog.Logger, ready chan<- string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("metrics listener: %w", err)
	}

	if host, _, err := net.SplitHostPort(ln.Addr().String()); err == nil {
		if ip := net.ParseIP(host); ip != nil && !ip.IsLoopback() {
			log.Warn("metrics endpoint is bound to a non-loopback address and has no authentication", "addr", ln.Addr().String())
		}
	}

	if ready != nil {
		ready <- ln.Addr().String()
	}

	srv := &http.Server{Handler: MetricsHandler(status), ReadHeaderTimeout: 10 * time.Second}

	go func() {
		<-ctx.Done()

		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		_ = srv.Shutdown(sctx)
	}()

	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}
