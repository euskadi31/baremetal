package config

import "fmt"

// Deprecations lists the settings of c that are still read but no longer have
// any effect, each with what to do instead. They are not errors, so that a
// file written for an earlier release keeps loading; callers report them.
func (c *Config) Deprecations() []string {
	var out []string

	for i, p := range c.Pools {
		if p.LegacyMaxRunners != 0 {
			out = append(out, fmt.Sprintf("pools[%d].max_runners (pool %q) is ignored: each node decides how many runners it "+
				"accepts, from its free resources and its own node.max_runners. Remove it.", i, p.Name))
		}
	}

	return out
}
