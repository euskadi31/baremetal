package controller

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/resources"
)

func nodeDisk(h *harness, id string) resources.Bytes {
	for _, n := range h.c.Status().Nodes {
		if n.ID == id {
			return n.Capacity.Disk
		}
	}

	return -1
}

// A node whose volume filled up after it connected must stop receiving
// runners it cannot host, and get them again once space is freed.
func TestReportedDiskCapacityGatesPlacement(t *testing.T) {
	t.Parallel()

	h := newHarness(t, harnessOpts{})
	sn := newScripted(t, h, "s1")
	full := resources.Spec{CPU: resources.Cores(8), Memory: 32 * resources.GiB, Disk: 5 * resources.GiB}

	sn.pipe.PushReport(fleet.Report{Capacity: &full})
	eventually(t, "disk capacity follows the report", func() bool { return nodeDisk(h, "s1") == 5*resources.GiB })

	// pool-a runners need 10GiB of disk: nothing may be sent to the node.
	h.listener("pool-a").deliver(github.Message{Initial: true, Stats: stats(1)})
	time.Sleep(100 * time.Millisecond)

	if n := sn.starts(); n != 0 {
		t.Fatalf("%d runner(s) sent to a node without disk space", n)
	}

	// Space freed: the next report alone places the waiting job.
	freed := full
	freed.Disk = 200 * resources.GiB
	sn.pipe.PushReport(fleet.Report{Capacity: &freed})

	eventually(t, "runner placed once disk is free", func() bool { return sn.starts() == 1 })
}

func TestCapacityChangesAreReportedOnce(t *testing.T) {
	t.Parallel()

	var buf strings.Builder

	c, err := New(Config{Pools: []config.Pool{testPool("pool-a", 2)}}, nil, newFakeGH(), nil, slog.New(slog.NewTextHandler(&buf, nil)))
	if err != nil {
		t.Fatal(err)
	}

	info := fleet.NodeInfo{Name: "n", OS: "linux", Arch: "amd64", Executors: []string{"native"},
		Capacity: resources.Spec{CPU: resources.Cores(8), Memory: 32 * resources.GiB, Disk: 100 * resources.GiB}}
	ns := &nodeState{info: info, ledger: resources.NewLedger(resources.LedgerConfig{Capacity: info.Capacity}), unfit: c.warnUnusableNode(info)}

	at := func(d resources.Bytes) *resources.Spec {
		s := info.Capacity
		s.Disk = d

		return &s
	}

	// Free space drifting by a few MiB is noise.
	if grew, unfit, again := c.applyCapacityLocked(ns, at(100*resources.GiB-10*resources.MiB)); grew || len(unfit)+len(again) != 0 || ns.info.Capacity.Disk != 100*resources.GiB {
		t.Fatalf("drift acted on: grew=%v unfit=%d again=%d disk=%s", grew, len(unfit), len(again), ns.info.Capacity.Disk)
	}

	if _, unfit, _ := c.applyCapacityLocked(ns, at(5*resources.GiB)); len(unfit) != 1 || unfit[0].cfg.Name != "pool-a" {
		t.Fatalf("want pool-a newly unfit, got %d", len(unfit))
	}

	if got := ns.ledger.Snapshot().Capacity.Disk; got != 5*resources.GiB {
		t.Fatalf("ledger disk = %s", got)
	}

	// Still unfit: not reported again.
	if _, unfit, _ := c.applyCapacityLocked(ns, at(2*resources.GiB)); len(unfit) != 0 {
		t.Fatal("unfit pool reported twice")
	}

	grew, _, again := c.applyCapacityLocked(ns, at(50*resources.GiB))
	if !grew || len(again) != 1 {
		t.Fatalf("grew=%v again=%d", grew, len(again))
	}
}

// warnUnusableNode prints readable sizes, not raw KiB counts.
func TestUnusableNodeWarningIsReadable(t *testing.T) {
	t.Parallel()

	var buf strings.Builder

	c, err := New(Config{Pools: []config.Pool{testPool("pool-a", 2)}}, nil, newFakeGH(), nil, slog.New(slog.NewTextHandler(&buf, nil)))
	if err != nil {
		t.Fatal(err)
	}

	c.warnUnusableNode(fleet.NodeInfo{Name: "mac", OS: "linux", Arch: "amd64", Executors: []string{"native"},
		Capacity: resources.Spec{CPU: resources.Cores(7), Memory: 14 * resources.GiB, Disk: 5153960 * resources.KiB}}) // 4.9GiB, pool needs 10GiB

	if out := buf.String(); !strings.Contains(out, "disk=4.9GiB") || strings.Contains(out, "KiB") {
		t.Fatalf("unreadable warning: %s", out)
	}
}
