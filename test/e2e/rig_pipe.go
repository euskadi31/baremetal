package e2e

import "github.com/euskadi31/baremetal/internal/fleet"

func newPipe(n fleet.Node) *fleet.Pipe { return fleet.NewPipe(n) }
