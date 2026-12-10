package rpc

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/fleet"
	pb "github.com/euskadi31/baremetal/proto/baremetal/v1"
)

// Limits applied to every remote message, in both directions.
const (
	maxLabelEntries = 32
	maxStringLen    = 256
	maxJITLen       = 64 << 10
	maxRunners      = 4096
	maxReportItems  = 4096
	maxCPUMilli     = 1_000_000
	maxBytes        = 1 << 50
)

var (
	poolRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	versionRe = regexp.MustCompile(`^(latest|v?[0-9]+(\.[0-9]+){0,3})$`)
	execRe    = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	imageRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,511}$`)
	nameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,99}$`)
	phaseOK   = map[fleet.EventKind]bool{
		fleet.EvPreparing: true, fleet.EvStarted: true, fleet.EvReady: true, fleet.EvRunning: true,
		fleet.EvExited: true, fleet.EvCleaned: true, fleet.EvCleanupFail: true, fleet.EvStartFailed: true,
	}
)

var errInvalid = errors.New("invalid message")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errInvalid, fmt.Sprintf(format, a...))
}

// ValidateStart checks a StartRunner request received from the controller.
// The agent applies it before doing anything with the request.
func ValidateStart(s *pb.StartRunner) error {
	switch {
	case s == nil:
		return invalid("missing start")
	case !executor.ValidID(s.RunnerId):
		return invalid("bad runner id")
	case !poolRe.MatchString(s.PoolId):
		return invalid("bad pool id")
	case !nameRe.MatchString(s.RunnerName):
		return invalid("bad runner name")
	case !execRe.MatchString(s.Executor):
		return invalid("bad executor")
	case s.Image != "" && !imageRe.MatchString(s.Image):
		return invalid("bad image reference")
	case !versionRe.MatchString(s.RunnerVersion) && s.RunnerVersion != "":
		return invalid("bad runner version")
	case s.JitConfig == "" || len(s.JitConfig) > maxJITLen || strings.ContainsAny(s.JitConfig, "\x00\r\n"):
		return invalid("bad jit config")
	}

	r := fromPBResources(s.Resources)
	if r.CPU <= 0 || r.CPU > maxCPUMilli || r.Memory <= 0 || r.Memory > maxBytes || r.Disk <= 0 || r.Disk > maxBytes {
		return invalid("resources out of range")
	}

	return nil
}

// ValidateStop checks a StopRunner request.
func ValidateStop(s *pb.StopRunner) error {
	if s == nil || !executor.ValidID(s.RunnerId) {
		return invalid("bad runner id")
	}

	return nil
}

// validateInfo checks a node's self-description. The ID is replaced by the
// certificate identity by the caller; here it is only length-checked.
func validateInfo(i fleet.NodeInfo) error {
	short := func(s string) bool { return len(s) <= maxStringLen && !strings.ContainsAny(s, "\x00\r\n") }

	switch {
	case i.OS == "" || i.Arch == "" || !short(i.OS) || !short(i.Arch) || !short(i.Name) || !short(i.Version):
		return invalid("bad node description")
	case len(i.Executors) > 16 || len(i.Labels) > maxLabelEntries:
		return invalid("too many executors or labels")
	case i.MaxRunners < 0 || i.MaxRunners > maxRunners:
		return invalid("max_runners out of range")
	case i.CPUOvercommit != 0 && (i.CPUOvercommit < 1 || i.CPUOvercommit > 64):
		return invalid("cpu_overcommit out of range")
	case i.Capacity.CPU < 0 || i.Capacity.CPU > maxCPUMilli || i.Capacity.Memory < 0 || i.Capacity.Memory > maxBytes || i.Capacity.Disk < 0 || i.Capacity.Disk > maxBytes:
		return invalid("capacity out of range")
	}

	for _, e := range i.Executors {
		if !execRe.MatchString(e) {
			return invalid("bad executor name")
		}
	}

	for k, v := range i.Labels {
		if !short(k) || !short(v) || k == "" {
			return invalid("bad label")
		}
	}

	return nil
}

func validateEvent(e *fleet.Event) error {
	if !executor.ValidID(e.RunnerID) {
		return invalid("bad runner id in event")
	}

	if !phaseOK[e.Kind] {
		return invalid("unknown event kind %q", e.Kind)
	}

	if len(e.Error) > 8192 {
		e.Error = e.Error[:8192]
	}

	return nil
}

func validateReport(r fleet.Report) error {
	if len(r.Runners) > maxReportItems {
		return invalid("report too large")
	}

	for _, x := range r.Runners {
		if !executor.ValidID(x.RunnerID) || !phaseOK[x.Phase] {
			return invalid("bad runner status")
		}
	}

	if c := r.Capacity; c != nil && (c.CPU < 0 || c.CPU > maxCPUMilli || c.Memory < 0 || c.Memory > maxBytes || c.Disk < 0 || c.Disk > maxBytes) {
		return invalid("bad capacity")
	}

	return nil
}
