package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunWorkflow(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	workflows := filepath.Join(root, ".github", "workflows")
	os.MkdirAll(workflows, 0o700)
	os.MkdirAll(filepath.Join(root, "deep"), 0o700)
	os.WriteFile(filepath.Join(workflows, "ci.yml"), []byte(`
jobs:
  a: {steps: [{uses: actions/checkout@v4}, {run: "echo ${{ matrix.v }} ${PWD##*/}; exit 3"}], strategy: {matrix: {v: [1, 2]}}}
  b: {steps: [{uses: some/scan@v1}]}
`), 0o600)
	cfg := filepath.Join(t.TempDir(), "packmule.yaml")
	os.WriteFile(cfg, []byte("host: {name: t, state_dir: "+t.TempDir()+"}\nremote: {fallback: local}\n"), 0o600)
	t.Chdir(filepath.Join(root, "deep"))

	for _, c := range []struct {
		args string
		code int
		want string
	}{
		// From a subfolder, the steps still start at the root of the checkout.
		{"--workflow ci.yml --job a --matrix v=2", 3, "2 " + filepath.Base(root) + "\n"},
		{"--workflow ../.github/workflows/ci.yml --job a --matrix v=1", 3, "1 " + filepath.Base(root) + "\n"},
		{"--workflow ci.yml --job b", 2, ""},
		{"--workflow none.yml", 2, ""},
		{"--workflow ci.yml --job a --matrix v", 2, ""},
		{"--workflow ci.yml --job a --matrix v=1 -- true", 2, ""},
		{"--workflow ci.yml --job a --matrix v=1 --staged", 2, ""},
		{"--job a -- true", 2, ""},
	} {
		var out, errs bytes.Buffer
		a := &app{configPath: cfg, stdout: &out, stderr: &errs}
		code, err := a.cmdRun(context.Background(), strings.Fields(c.args))
		if code != c.code || out.String() != c.want {
			t.Errorf("run %s: exit %d, want %d, output %q (%v)\n%s", c.args, code, c.code, out.String(), err, errs.String())
		}
	}
}
