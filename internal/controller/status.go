package controller

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
)

// StatusMetaKey is the storage meta key under which the controller publishes
// its status for CLI commands running in other processes.
const StatusMetaKey = "status"

// Status is a point-in-time view of the controller.
type Status struct {
	Version   string    `json:"version"`
	StartedAt time.Time `json:"started_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// GitHubURL is the target when there is exactly one; see PoolStatus for
	// the target of each pool.
	GitHubURL string       `json:"github_url"`
	Targets   []string     `json:"targets,omitempty"`
	Pools     []PoolStatus `json:"pools"`
	Nodes     []NodeStatus `json:"nodes"`
}

// PoolStatus summarizes one pool.
type PoolStatus struct {
	// Name is the pool ID: the pool name, or "<target>/<pool>" with several targets.
	Name            string `json:"name"`
	Target          string `json:"target,omitempty"`
	GitHubURL       string `json:"github_url,omitempty"`
	ScaleSetID      int    `json:"scale_set_id"`
	RunsOn          string `json:"runs_on"`
	GitHubConnected bool   `json:"github_connected"`
	GitHubError     string `json:"github_error,omitempty"`
	AssignedJobs    int    `json:"assigned_jobs"`
	Desired         int    `json:"desired_runners"`
	Starting        int    `json:"starting"`
	Idle            int    `json:"idle"`
	Running         int    `json:"running"`
	Stopping        int    `json:"stopping"`
	// Capacity is how many runners the pool's eligible nodes accept right
	// now (the count advertised to GitHub): each node decides its share.
	Capacity int `json:"capacity"`
}

// NodeStatus summarizes one node.
type NodeStatus struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	OS        string         `json:"os"`
	Arch      string         `json:"arch"`
	Connected bool           `json:"connected"`
	Draining  bool           `json:"draining"`
	Capacity  resources.Spec `json:"capacity"`
	Reserved  resources.Spec `json:"reserved"`
	Free      resources.Spec `json:"free"`
	Runners   int            `json:"runners"`
	// MaxRunners is how many runners the node accepts at once; 0 means as
	// many as its free resources allow.
	MaxRunners int       `json:"max_runners"`
	LastSeen   time.Time `json:"last_seen,omitzero"`
}

// Status returns the current status.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()

	st := Status{Version: c.cfg.Version, StartedAt: c.started, UpdatedAt: c.clock.Now()}

	urls := map[string]bool{}

	for _, t := range c.cfg.Targets {
		urls[t.Target.URL] = true

		if t.Name != "" {
			st.Targets = append(st.Targets, t.Name)
		}
	}

	if len(urls) == 1 {
		st.GitHubURL = c.cfg.Targets[0].Target.URL
	}

	sort.Strings(st.Targets)

	for _, p := range c.pools {
		ps := PoolStatus{
			Name: p.cfg.Name, Target: p.targetName, GitHubURL: p.target.URL,
			ScaleSetID: p.scaleSetID, RunsOn: p.cfg.Labels[0], GitHubConnected: p.ghConnected, GitHubError: p.ghLastErr,
			AssignedJobs: p.stats.TotalAssignedJobs, Desired: p.desired, Capacity: p.capacity,
		}

		for _, rs := range c.runners {
			if rs.inst.PoolID != p.cfg.Name {
				continue
			}

			switch rs.inst.State {
			case runner.Reserved, runner.Preparing, runner.Starting:
				ps.Starting++
			case runner.Ready:
				ps.Idle++
			case runner.Running:
				ps.Running++
			case runner.Stopping, runner.Cleaning, runner.CleanupFailed, runner.Failed:
				ps.Stopping++
			}
		}

		st.Pools = append(st.Pools, ps)
	}

	sort.Slice(st.Pools, func(i, j int) bool { return st.Pools[i].Name < st.Pools[j].Name })

	for id, n := range c.nodes {
		snap := n.ledger.Snapshot()
		st.Nodes = append(st.Nodes, NodeStatus{
			ID: id, Name: n.info.Name, OS: n.info.OS, Arch: n.info.Arch, Connected: n.connected && c.clock.Now().Sub(n.lastSeen) <= c.cfg.HeartbeatTimeout,
			Draining: n.draining, Capacity: snap.Capacity, Reserved: snap.Used, Free: snap.Free, Runners: len(snap.Reservations),
			MaxRunners: n.info.MaxRunners, LastSeen: n.lastSeen,
		})
	}

	sort.Slice(st.Nodes, func(i, j int) bool { return st.Nodes[i].Name < st.Nodes[j].Name })

	return st
}

// writeStatus publishes Status for other processes (the CLI).
func (c *Controller) writeStatus(ctx context.Context) {
	data, err := json.Marshal(c.Status())
	if err != nil {
		return
	}

	if err := c.store.SetMeta(ctx, StatusMetaKey, string(data)); err != nil {
		c.log.Warn("publish status", "error", err)
	}
}
