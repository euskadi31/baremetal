//go:build windows

package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

func connect() (*mgr.Mgr, error) {
	m, err := mgr.Connect()
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return nil, fmt.Errorf("%w: %s", ErrNeedsElevation, scmElevation)
		}

		return nil, err
	}

	return m, nil
}

func scmInstall(_ context.Context, sp Spec) error {
	m, err := connect()
	if err != nil {
		return err
	}
	defer func() { _ = m.Disconnect() }()

	cfg := mgr.Config{
		DisplayName: sp.DisplayName, Description: sp.Description, StartType: mgr.StartAutomatic,
		DelayedAutoStart: true, ServiceStartName: sp.RunAs, BinaryPathName: CommandLine(sp),
	}

	s, err := m.OpenService(sp.Name)
	if err == nil {
		// Idempotent: update the existing definition in place.
		defer s.Close()

		old, cerr := s.Config()
		if cerr != nil {
			return cerr
		}

		old.DisplayName, old.Description, old.StartType = cfg.DisplayName, cfg.Description, cfg.StartType
		old.DelayedAutoStart, old.ServiceStartName, old.BinaryPathName = cfg.DelayedAutoStart, cfg.ServiceStartName, cfg.BinaryPathName

		if err := s.UpdateConfig(old); err != nil {
			return fmt.Errorf("update service: %w", err)
		}

		return setRecovery(s)
	}

	// The SCM executable path is passed separately; args are part of BinaryPathName.
	s, err = m.CreateService(sp.Name, sp.Exec, cfg)
	if err != nil {
		return fmt.Errorf("create service: %w", err)
	}
	defer s.Close()

	// CreateService quotes Exec and appends args; rewrite to the full command line.
	c, err := s.Config()
	if err == nil {
		c.BinaryPathName = CommandLine(sp)
		_ = s.UpdateConfig(c)
	}

	return setRecovery(s)
}

func setRecovery(s *mgr.Service) error {
	return s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: time.Minute},
	}, 86400)
}

func openService(name string) (*mgr.Mgr, *mgr.Service, error) {
	m, err := connect()
	if err != nil {
		return nil, nil, err
	}

	s, err := m.OpenService(name)
	if err != nil {
		_ = m.Disconnect()

		return nil, nil, fmt.Errorf("service %q is not installed: %w", name, err)
	}

	return m, s, nil
}

func scmDelete(_ context.Context, name string) error {
	m, s, err := openService(name)
	if err != nil {
		return err
	}
	defer func() { _ = m.Disconnect() }()
	defer s.Close()

	return s.Delete()
}

func scmControl(ctx context.Context, name string, op Op) error {
	m, s, err := openService(name)
	if err != nil {
		return err
	}
	defer func() { _ = m.Disconnect() }()
	defer s.Close()

	switch op {
	case OpStart:
		if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
			return err
		}

		return nil
	case OpStop:
		st, err := s.Control(svc.Stop)
		if err != nil {
			if errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
				return nil
			}

			return err
		}

		deadline := time.Now().Add(3 * time.Minute) // stop includes the runner grace period

		for st.State != svc.Stopped {
			if time.Now().After(deadline) || ctx.Err() != nil {
				return errors.New("timed out waiting for the service to stop")
			}

			time.Sleep(500 * time.Millisecond)

			if st, err = s.Query(); err != nil {
				return err
			}
		}

		return nil
	}

	return fmt.Errorf("unsupported operation %q", op)
}

func scmStatus(_ context.Context, name string) (Status, error) {
	m, err := connect()
	if err != nil {
		return Status{State: StateUnknown}, err
	}
	defer func() { _ = m.Disconnect() }()

	s, err := m.OpenService(name)
	if err != nil {
		return Status{State: StateNotInstalled}, nil //nolint:nilerr // absent service is a normal state
	}
	defer s.Close()

	st, err := s.Query()
	if err != nil {
		return Status{State: StateUnknown}, err
	}

	out := Status{Installed: true, PID: int(st.ProcessId)}

	switch st.State {
	case svc.Running, svc.StartPending, svc.ContinuePending:
		out.State = StateRunning
	case svc.Stopped, svc.StopPending, svc.Paused, svc.PausePending:
		out.State = StateStopped
	default:
		out.State = StateUnknown
	}

	if cfg, err := s.Config(); err == nil {
		out.Enabled = cfg.StartType == mgr.StartAutomatic
	}

	return out, nil
}

// IsWindowsService reports whether the process was started by the SCM.
func IsWindowsService() bool {
	ok, err := svc.IsWindowsService()

	return err == nil && ok
}

type handler struct {
	run func(ctx context.Context) error
}

func (h *handler) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown

	status <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)

	go func() { done <- h.run(ctx) }()

	status <- svc.Status{State: svc.Running, Accepts: accepted}

	for {
		select {
		case err := <-done:
			status <- svc.Status{State: svc.StopPending}

			if err != nil {
				return true, 1
			}

			return false, 0
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				// Runner shutdown has its own grace period; give the SCM a wait hint.
				status <- svc.Status{State: svc.StopPending, WaitHint: stopWaitHintMs}

				cancel()

				if err := <-done; err != nil {
					return true, 1 // as when the run ends on its own with an error
				}

				return false, 0
			}
		}
	}
}

// stopWaitHintMs is the stop wait hint given to the SCM (3 minutes): runner
// shutdown has its own grace period.
const stopWaitHintMs uint32 = 3 * 60 * 1000

// RunWindowsService runs fn under the SCM until the service is stopped.
func RunWindowsService(name string, fn func(context.Context) error) error {
	return svc.Run(name, &handler{run: fn})
}
