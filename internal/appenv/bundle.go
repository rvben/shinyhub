package appenv

import (
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"

	"github.com/rvben/shinyhub/internal/boundtoml"
	"github.com/rvben/shinyhub/internal/storage"
)

// The limits of a manifest the server reads. An app can change the version it
// runs from, so they also hold for a manifest that was accepted at its upload.
const (
	// MaxManifestBytes leaves room for the largest environment ValidateBundle
	// accepts.
	MaxManifestBytes = 8 << 20
	// MaxManifestCost is the limit for boundtoml.Decode. Decoding at most this
	// cost stays within a bounded amount of memory; values cost nothing by
	// their length.
	MaxManifestCost = 1 << 20
)

var bundleEnvKey = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// ValidateBundle checks the plaintext, versioned app.env declarations. Platform
// identity and launch variables are reserved; values never appear in errors.
func ValidateBundle(values map[string]string) error {
	if len(values) > 100 {
		return fmt.Errorf("env exceeds 100 keys")
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if !bundleEnvKey.MatchString(key) || strings.HasPrefix(key, "SHINYHUB_") || key == "PORT" {
			return fmt.Errorf("invalid or reserved env key %q", key)
		}
		if len(values[key]) > 64*1024 {
			return fmt.Errorf("env value for %q exceeds 64 KiB", key)
		}
		if strings.ContainsRune(values[key], 0) {
			return fmt.Errorf("env value for %q contains NUL", key)
		}
	}
	return nil
}

// LoadBundle reads only app.env, so process startup does not depend on the
// deploy engine. Missing manifests remain optional; unreadable or invalid env
// fails closed on every activation, including wake, rollback and scheduled runs.
func LoadBundle(dir string) (map[string]string, error) {
	if dir == "" {
		return nil, nil
	}
	data, err := storage.ReadBundleFile(dir, "shinyhub.toml", MaxManifestBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read bundle env: %w", err)
	}
	var manifest struct {
		App struct {
			Env map[string]string `toml:"env"`
		} `toml:"app"`
	}
	meta, err := boundtoml.Decode(data, &manifest, MaxManifestCost)
	if err != nil {
		return nil, fmt.Errorf("parse bundle env: %w", err)
	}
	if meta.IsDefined("app", "env") && meta.Type("app", "env") != "Hash" {
		return nil, fmt.Errorf("app.env must be a table of strings")
	}
	if err := ValidateBundle(manifest.App.Env); err != nil {
		return nil, err
	}
	return manifest.App.Env, nil
}

// WithBundle overlays plaintext bundle values without changing or aliasing the
// stored environment. Shadowed secrets are removed from the secret channel so
// runtimes cannot accidentally give them precedence over the explicit bundle.
func WithBundle(env, secretEnv []string, dir string) ([]string, []string, error) {
	values, err := LoadBundle(dir)
	if err != nil {
		return nil, nil, err
	}
	if len(values) == 0 {
		return env, secretEnv, nil
	}
	filter := func(in []string) []string {
		out := make([]string, 0, len(in))
		for _, entry := range in {
			key, _, _ := strings.Cut(entry, "=")
			if _, overridden := values[key]; !overridden {
				out = append(out, entry)
			}
		}
		return out
	}
	env, secretEnv = filter(env), filter(secretEnv)
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env, secretEnv, nil
}
