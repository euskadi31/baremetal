package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/controller"
	"github.com/euskadi31/baremetal/internal/resources"
)

func sampleStatus() controller.Status {
	return controller.Status{
		Version: "v1",
		Pools:   []controller.PoolStatus{{Name: "baremetal-linux", AssignedJobs: 3, Desired: 3, Capacity: 4, Running: 2, Idle: 1, GitHubConnected: true}},
		Nodes: []controller.NodeStatus{{
			Name: "mini", Connected: true, Runners: 3,
			Capacity: resources.Spec{CPU: 8000, Memory: 16 * resources.GiB, Disk: 100 * resources.GiB},
			Reserved: resources.Spec{CPU: 6000, Memory: 12 * resources.GiB, Disk: 60 * resources.GiB},
		}},
	}
}

func TestWriteMetrics(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	WriteMetrics(&buf, sampleStatus())

	out := buf.String()
	for _, want := range []string{
		`baremetal_info{version="v1"} 1`,
		`baremetal_pool_assigned_jobs{pool="baremetal-linux"} 3`,
		`baremetal_pool_runners{pool="baremetal-linux",state="running"} 2`,
		`baremetal_pool_github_connected{pool="baremetal-linux"} 1`,
		`baremetal_node_connected{node="mini"} 1`,
		`baremetal_node_cpu_millicores{node="mini",kind="reserved"} 6000`,
		`# TYPE baremetal_node_memory_bytes gauge`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}

	// No per-runner labels: cardinality must stay bounded.
	if strings.Contains(out, "runner=") {
		t.Error("metrics must not carry per-runner labels")
	}
}

func TestServeMetrics(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)

	go func() {
		done <- ServeMetrics(ctx, "127.0.0.1:0", sampleStatus, slog.New(slog.DiscardHandler), ready)
	}()

	addr := <-ready

	resp, err := http.Get("http://" + addr + "/metrics") //nolint:noctx // test against a local listener
	if err != nil {
		t.Fatal(err)
	}

	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != 200 || !strings.Contains(string(body), "baremetal_info") || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("server did not stop")
	}

	if err := ServeMetrics(context.Background(), "256.0.0.1:0", sampleStatus, slog.New(slog.DiscardHandler), nil); err == nil {
		t.Fatal("bad address must fail")
	}
}
