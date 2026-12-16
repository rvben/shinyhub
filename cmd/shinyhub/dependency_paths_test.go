package main

import (
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// dependencyManifest matches the files the dependency workflow may rewrite.
var dependencyManifest = regexp.MustCompile(`(^|/)(go\.(mod|sum)|package(-lock)?\.json|pyproject\.toml|uv\.lock|[^/]*requirements[^/]*\.txt)$`)

func workflowAllowedPaths(t *testing.T, root, workflow string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, ".github", "workflows", workflow))
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Jobs map[string]struct {
			With map[string]any `yaml:"with"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, job := range parsed.Jobs {
		if value, ok := job.With["allowed-paths"].(string); ok {
			return strings.Fields(value)
		}
	}
	t.Fatalf("%s has no allowed-paths input", workflow)
	return nil
}

// The updater rewrites every manifest it finds, and the publisher and the
// reviewer each reject a proposal that touches a file outside their own list. A
// manifest missing from either list therefore fails the whole weekly run.
func TestDependencyWorkflowsCoverEveryManifest(t *testing.T) {
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Skip("needs a Git checkout to list tracked files")
	}
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var manifests []string
	for _, file := range strings.Split(string(out), "\x00") {
		if dependencyManifest.MatchString(file) {
			manifests = append(manifests, file)
		}
	}
	if len(manifests) == 0 {
		t.Fatal("found no tracked dependency manifests")
	}
	for _, workflow := range []string{"dependencies.yml", "review-upd.yml"} {
		allowed := workflowAllowedPaths(t, root, workflow)
		for _, manifest := range manifests {
			covered := false
			for _, pattern := range allowed {
				if ok, err := path.Match(pattern, manifest); err != nil {
					t.Fatalf("%s: pattern %q: %v", workflow, pattern, err)
				} else if ok {
					covered = true
					break
				}
			}
			if !covered {
				t.Errorf("%s: allowed-paths does not cover %s", workflow, manifest)
			}
		}
	}
}
