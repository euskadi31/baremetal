package main

import (
	"errors"

	"github.com/euskadi31/baremetal/internal/github"
)

// authCode maps GitHub authentication failures to their own exit code.
func authCode(err error) int {
	if errors.Is(err, github.ErrAuth) {
		return exitAuth
	}

	return exitFailure
}
