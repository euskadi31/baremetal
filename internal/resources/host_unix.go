//go:build unix

package resources

import "golang.org/x/sys/unix"

func diskUsage(path string) (free, size Bytes, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}

	bs := int64(st.Bsize) //nolint:gosec // block size is small and positive

	return Bytes(int64(st.Bavail) * bs), Bytes(int64(st.Blocks) * bs), nil //nolint:gosec // bounded by device size
}
