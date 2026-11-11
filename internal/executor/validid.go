package executor

import "regexp"

var idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidID reports whether id is safe to use as a directory name and a
// container name: no separators, no traversal, bounded length.
func ValidID(id string) bool { return idRe.MatchString(id) && id != "." && id != ".." }
