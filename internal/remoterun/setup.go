package remoterun

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// RepoFile is the optional file at the root of a checkout that tells packmule
// run how to prepare the build box worktree.
const RepoFile = ".packmule.yaml"

// SetupSpec is the dependency setup step that runs in the build box worktree
// before the command. It runs again only when an input file changed or an
// output is missing.
type SetupSpec struct {
	// Command runs with bash -lc at the root of the worktree.
	Command string `yaml:"command"`
	// Inputs are Git globs of files whose content decides whether the setup
	// runs again, such as lock files.
	Inputs []string `yaml:"inputs"`
	// Outputs are paths that the setup makes, such as node_modules. If one is
	// missing, the setup runs again.
	Outputs []string `yaml:"outputs"`
}

type repoFile struct {
	Setup *SetupSpec `yaml:"setup"`
}

// lockfileSetups are the setups packmule run uses when the checkout has no
// .packmule.yaml setup. The first lock file found at the root wins.
var lockfileSetups = []struct {
	lock string
	spec SetupSpec
}{
	{"pnpm-lock.yaml", SetupSpec{Command: "pnpm install --frozen-lockfile", Inputs: []string{"pnpm-lock.yaml", "pnpm-workspace.yaml", "package.json", ".npmrc", ".nvmrc", ".node-version"}}},
	{"package-lock.json", SetupSpec{Command: "npm ci", Inputs: []string{"package-lock.json", "package.json", ".npmrc", ".nvmrc", ".node-version"}}},
	{"yarn.lock", SetupSpec{Command: "yarn install --frozen-lockfile", Inputs: []string{"yarn.lock", "package.json", ".yarnrc", ".yarnrc.yml", ".nvmrc", ".node-version"}}},
	{"bun.lock", SetupSpec{Command: "bun install --frozen-lockfile", Inputs: []string{"bun.lock", "package.json"}}},
	{"bun.lockb", SetupSpec{Command: "bun install --frozen-lockfile", Inputs: []string{"bun.lockb", "package.json"}}},
}

// loadSetup reads the setup of the checkout at root. It returns nil when the
// checkout needs none.
func loadSetup(root string) (*SetupSpec, error) {
	data, err := os.ReadFile(filepath.Join(root, RepoFile))
	switch {
	case err == nil:
		var f repoFile
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: %v", RepoFile, err)
		}
		if f.Setup != nil {
			if strings.TrimSpace(f.Setup.Command) == "" {
				return nil, nil // `setup: {}` turns the setup off
			}
			if err := f.Setup.check(); err != nil {
				return nil, fmt.Errorf("%s: %v", RepoFile, err)
			}
			return f.Setup, nil
		}
	case !os.IsNotExist(err):
		return nil, err
	}
	for _, l := range lockfileSetups {
		if _, err := os.Stat(filepath.Join(root, l.lock)); err == nil {
			s := l.spec
			s.Outputs = []string{"node_modules"}
			return &s, nil
		}
	}
	return nil, nil
}

func (s *SetupSpec) check() error {
	for _, p := range append(append([]string{}, s.Inputs...), s.Outputs...) {
		if !safeRel(p) {
			return fmt.Errorf("setup path %q must be a relative path inside the checkout", p)
		}
	}
	return nil
}

func safeRel(p string) bool {
	if p == "" || strings.ContainsAny(p, "\t\n\x00") || strings.HasPrefix(p, "/") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return false
		}
	}
	return true
}

// encode writes the spec in the form packmule-worker reads from --setup64:
// lines of "cmd\t<base64>", "in\t<glob>" and "out\t<path>".
func (s *SetupSpec) encode() string {
	if s == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "cmd\t%s\n", base64.StdEncoding.EncodeToString([]byte(s.Command)))
	for _, p := range s.Inputs {
		fmt.Fprintf(&b, "in\t%s\n", p)
	}
	for _, p := range s.Outputs {
		fmt.Fprintf(&b, "out\t%s\n", p)
	}
	return base64.StdEncoding.EncodeToString([]byte(b.String()))
}
