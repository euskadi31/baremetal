package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"gopkg.in/yaml.v3"
)

// migrations[i] upgrades a document from schema version i+1 to i+2 on the
// generic YAML tree, before strict decoding. There is only one schema so far.
var migrations []func(doc map[string]any) error

// Parse decodes YAML into a Config, applying schema migrations and defaults.
// Unknown keys are rejected so typos surface immediately. It does not
// validate; call Validate.
func Parse(data []byte) (*Config, error) {
	var probe struct {
		Version int `yaml:"version"`
	}

	if err := yaml.Unmarshal(data, &probe); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	version := probe.Version
	if version == 0 {
		version = CurrentVersion
	}

	if version > CurrentVersion {
		return nil, fmt.Errorf("config version %d is newer than this binary supports (%d): upgrade baremetal", version, CurrentVersion)
	}

	if version < CurrentVersion {
		var doc map[string]any
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}

		for v := version; v < CurrentVersion; v++ {
			if err := migrations[v-1](doc); err != nil {
				return nil, fmt.Errorf("migrate config from v%d: %w", v, err)
			}
		}

		doc["version"] = CurrentVersion

		var err error
		if data, err = yaml.Marshal(doc); err != nil {
			return nil, fmt.Errorf("migrate config: %w", err)
		}
	}

	var cfg Config

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	cfg.ApplyDefaults()

	return &cfg, nil
}

// Load reads path, parses it and applies environment overrides.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path comes from the operator
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	cfg, err := Parse(data)
	if err != nil {
		return nil, err
	}

	cfg.ApplyEnv(os.LookupEnv)

	return cfg, nil
}

// ApplyEnv applies BAREMETAL_* environment overrides. Secrets are not read
// here; they are resolved by the secrets package.
func (c *Config) ApplyEnv(lookup func(string) (string, bool)) {
	set := func(key string, dst *string) {
		if v, ok := lookup(key); ok && v != "" {
			*dst = v
		}
	}

	set("BAREMETAL_MODE", &c.Mode)
	set("BAREMETAL_DATA_DIR", &c.DataDir)
	set("BAREMETAL_LOG_LEVEL", &c.Log.Level)
	set("BAREMETAL_LOG_FORMAT", &c.Log.Format)
	set("BAREMETAL_GITHUB_URL", &c.GitHub.URL)
	set("BAREMETAL_CONTROLLER_LISTEN", &c.Controller.Listen)
	set("BAREMETAL_CONTROLLER", &c.Agent.Controller)
	set("BAREMETAL_NODE_NAME", &c.Node.Name)
}

// Marshal renders the config as YAML.
func (c *Config) Marshal() ([]byte, error) {
	var buf bytes.Buffer

	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)

	if err := enc.Encode(c); err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}

	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}

	return buf.Bytes(), nil
}
