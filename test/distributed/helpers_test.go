package distributed

import (
	"testing"

	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/controller"
	"github.com/euskadi31/baremetal/internal/enrollment"
)

type controllerConfig = controller.Config

func mustPKI(t *testing.T, a *agentProc) *enrollment.PKI {
	t.Helper()

	p, err := enrollment.LoadPKI(app.AgentPKIDir(a.cfg))
	if err != nil {
		t.Fatal(err)
	}

	return p
}
