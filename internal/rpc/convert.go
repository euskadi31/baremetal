// Package rpc carries the fleet protocol (internal/fleet) over gRPC with
// mutual TLS. Agents always dial the controller; the controller never opens
// connections to agents. The protocol contains only runner lifecycle
// operations: there is no remote shell or arbitrary command execution.
package rpc

import (
	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/resources"
	pb "github.com/euskadi31/baremetal/proto/baremetal/v1"
)

func toPBResources(r resources.Spec) *pb.Resources {
	return &pb.Resources{CpuMilli: int64(r.CPU), MemoryBytes: int64(r.Memory), DiskBytes: int64(r.Disk)}
}

func fromPBResources(r *pb.Resources) resources.Spec {
	if r == nil {
		return resources.Spec{}
	}

	return resources.Spec{CPU: resources.MilliCPU(r.CpuMilli), Memory: resources.Bytes(r.MemoryBytes), Disk: resources.Bytes(r.DiskBytes)}
}

func toPBInfo(i fleet.NodeInfo) *pb.NodeInfo {
	return &pb.NodeInfo{
		Id: i.ID, Name: i.Name, Os: i.OS, Arch: i.Arch, Executors: i.Executors, Labels: i.Labels,
		Capacity: toPBResources(i.Capacity), MaxRunners: int32(i.MaxRunners), CpuOvercommit: i.CPUOvercommit, Version: i.Version, //nolint:gosec // bounded by validation
	}
}

func fromPBInfo(i *pb.NodeInfo) fleet.NodeInfo {
	if i == nil {
		return fleet.NodeInfo{}
	}

	return fleet.NodeInfo{
		ID: i.Id, Name: i.Name, OS: i.Os, Arch: i.Arch, Executors: i.Executors, Labels: i.Labels,
		Capacity: fromPBResources(i.Capacity), MaxRunners: int(i.MaxRunners), CPUOvercommit: i.CpuOvercommit, Version: i.Version,
	}
}

func toPBCommand(id uint64, c fleet.Command) *pb.Command {
	out := &pb.Command{RequestId: id}

	switch {
	case c.Start != nil:
		s := c.Start
		out.Op = &pb.Command_Start{Start: &pb.StartRunner{
			RunnerId: s.RunnerID, PoolId: s.PoolID, RunnerName: s.RunnerName, Executor: s.Executor, Image: s.Image,
			RunnerVersion: s.RunnerVersion, Resources: toPBResources(s.Resources), JitConfig: s.JIT.Reveal(),
		}}
	case c.Stop != nil:
		out.Op = &pb.Command_Stop{Stop: &pb.StopRunner{RunnerId: c.Stop.RunnerID}}
	}

	return out
}

func fromPBStart(s *pb.StartRunner) fleet.StartRunner {
	return fleet.StartRunner{
		RunnerID: s.RunnerId, PoolID: s.PoolId, RunnerName: s.RunnerName, Executor: s.Executor, Image: s.Image,
		RunnerVersion: s.RunnerVersion, Resources: fromPBResources(s.Resources), JIT: executor.Secret(s.JitConfig),
	}
}

func toPBEvent(e fleet.Event) *pb.Event {
	return &pb.Event{RunnerId: e.RunnerID, Kind: string(e.Kind), ExitCode: int32(e.ExitCode), Forced: e.Forced, Error: e.Error} //nolint:gosec // exit codes are small
}

func fromPBEvent(e *pb.Event) fleet.Event {
	return fleet.Event{RunnerID: e.RunnerId, Kind: fleet.EventKind(e.Kind), ExitCode: int(e.ExitCode), Forced: e.Forced, Error: e.Error}
}

func toPBReport(r fleet.Report) *pb.Report {
	out := &pb.Report{}
	for _, x := range r.Runners {
		out.Runners = append(out.Runners, &pb.RunnerStatus{RunnerId: x.RunnerID, Phase: string(x.Phase)})
	}

	if r.Capacity != nil {
		out.Capacity = toPBResources(*r.Capacity)
	}

	return out
}

func fromPBReport(r *pb.Report) fleet.Report {
	out := fleet.Report{}
	for _, x := range r.Runners {
		out.Runners = append(out.Runners, fleet.RunnerStatus{RunnerID: x.RunnerId, Phase: fleet.EventKind(x.Phase)})
	}

	if r.Capacity != nil {
		c := fromPBResources(r.Capacity)
		out.Capacity = &c
	}

	return out
}
