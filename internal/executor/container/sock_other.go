//go:build !unix

package container

func socketGID(string) (uint32, bool) { return 0, false }
