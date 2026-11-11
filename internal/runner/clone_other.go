//go:build !darwin

package runner

func fastClone(_, _ string) (bool, error) { return false, nil }
