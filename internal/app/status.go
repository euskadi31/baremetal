package app

import (
	"encoding/json"

	"github.com/euskadi31/baremetal/internal/controller"
)

func parseStatus(raw string) (*controller.Status, error) {
	var st controller.Status
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil, err
	}

	return &st, nil
}
