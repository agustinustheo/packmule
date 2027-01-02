package workflow

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// run runs the script of a job like packmule run does, in a folder with the
// folder sub, and returns its output and exit code.
func run(t *testing.T, yml, job string, matrix map[string]string) (out string, code int, notes string) {
	t.Helper()
	script, n, err := Script([]byte(yml), job, matrix)
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command("bash", "-c", script)
	c.Dir = t.TempDir()
	os.Mkdir(c.Dir+"/sub", 0o700)
	b, err := c.Output()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	return string(b), c.ProcessState.ExitCode(), strings.Join(n, "\n")
}

func TestStepsRunLikeOnGitHub(t *testing.T) {
	out, code, notes := run(t, `
on: push
env: {A: workflow, B: workflow, N: 1.10, name: n, failed: f}
defaults: {run: {working-directory: sub}}
jobs:
  other: {runs-on: ubuntu-latest, steps: [{run: echo other}]}
  test:
    runs-on: ${{ fromJSON(needs.route.outputs.runner) }}
    if: github.ref == 'refs/heads/main'
    env: {B: job, C: "${{ matrix.os }}", PLAN: "${{ needs.plan.outputs.tests }}"}
    strategy: {matrix: {os: [linux, other], size: [10000000]}}
    steps:
      - uses: actions/checkout@v4
      - uses: some/deploy@v1
        if: github.event_name == 'push'
        env: {SECRET: '${{ secrets.DEPLOY }}'}
      - run: echo skipped-var
        if: vars.ENABLE_EXTRA == '1'
      - run: echo "$A $B $C $N it's ${{ matrix.size }} ${PWD##*/}"
        env: {A: "step ${{ env.B }}"}
      - run: test "$A" = workflow && cd .. && test "$PWD" = '${{ github.workspace }}' && test -d '${{ runner.temp }}'
      - if: env.PLAN != 'skip' && runner.os == 'Linux'
        run: |
          echo "ADDED=a=b" >> "$GITHUB_ENV"
          echo "dir=d" >> "$GITHUB_ENV"
          printf 'LINES<<END\none\n\ntwo\nEND\n' >> "$GITHUB_ENV"
          mkdir bin; printf '#!/bin/sh\necho tool' > bin/tool; chmod +x bin/tool
          echo "$PWD/bin" >> "$GITHUB_PATH"
          X=lost
      - run: echo "$ADDED [$LINES] $(tool) ${X-unset} $name $failed $dir"
        working-directory: .
      - run: echo matrix-off
        if: matrix.os == 'other'
`, "test", map[string]string{"os": "linux"})
	want := "step job job linux 1.1 it's 10000000 sub\na=b [one\n\ntwo] tool unset n f d\n"
	if out != want || code != 0 {
		t.Errorf("exit %d, got:\n%s\nwant:\n%s", code, out, want)
	}
	for _, w := range []string{"actions/checkout", "some/deploy@v1 (if: github.event_name == 'push')", "echo matrix-off", "needs.plan.outputs.tests", "vars.ENABLE_EXTRA"} {
		if !strings.Contains(notes, w) {
			t.Errorf("the notes do not name %q:\n%s", w, notes)
		}
	}
}

func TestFailedStep(t *testing.T) {
	out, code, _ := run(t, `
jobs:
  test:
    steps:
      - run: |
          git submodule sync -- lib
          git -c protocol.version=2 \
            submodule update --init --force lib
      - {run: "false; echo not-here", continue-on-error: "${{ needs.plan.outputs.x == '' }}"}
      - {run: "true", if: failure()}
      - run: false | echo pipe
      - {run: "echo before; exit 7; echo after"}
      - run: echo skipped
      - {run: echo cleanup, if: always()}
      - {run: echo report; exit 9, if: "${{ failure() && github.event_name == 'pull_request' }}"}
`, "", nil)
	if want := "pipe\nbefore\ncleanup\nreport\n"; out != want || code != 7 {
		t.Errorf("exit %d, want 7, got:\n%s", code, out)
	}
	for shell, want := range map[string]int{"bash": 1, "sh": 0} {
		if _, code, _ := run(t, "jobs: {a: {steps: [{run: 'false | true', shell: "+shell+"}]}}", "a", nil); code != want {
			t.Errorf("shell %s: a failed pipe exits %d, want %d", shell, code, want)
		}
	}
}

func TestJobsThatCannotRun(t *testing.T) {
	for _, c := range []struct{ job, want string }{
		{"steps: [{uses: some/scan@v1}]", "some/scan@v1"},
		{"steps: [{uses: actions/checkout@v4, with: {repository: a/b}}]", "another repository"},
		{"steps: [{run: deploy, env: {T: '${{ secrets.T }}'}}]", "secrets.T"},
		{"steps: [{run: deploy, if: env.T != '', env: {T: '${{ secrets.T }}'}}]", "secrets.T"},
		{"steps: [{run: 'gh --token ${{ github.token }}'}]", "github.token"},
		{"steps: [{run: 'echo ${{ steps.a.outputs.b }}'}]", "steps.a.outputs.b"},
		{"steps: [{run: a, if: \"contains(github.ref, 'x')\"}]", "contains"},
		{"steps: [{run: a, if: \"github.ref == 'x\"}]", "github.ref"},
		{"steps: [{run: 'echo X=1 >> $GITHUB_ENV'}, {run: a, if: env.X == 1}]", "env.X"},
		{"steps: [{run: a, shell: pwsh}]", "pwsh"},
		{"steps: [{run: 'git submodule update --init && make'}]", "submodules"},
		{"services: {db: {image: postgres}}", "services"},
		{"container: node:22", "container"},
		{"uses: ./.github/workflows/x.yml", "x.yml"},
		{"{runs-on: '${{ matrix.os }}', strategy: {matrix: {os: [windows-2025]}}}", "windows"},
		{"runs-on: [self-hosted, macOS]", "macos"},
		{"strategy: {matrix: {a: [1, 2]}}", "a=1\n  a=2"},
		{"strategy: {matrix: '${{ fromJSON(needs.a.outputs.m) }}'}", "matrix"},
	} {
		job := c.job
		if !strings.HasPrefix(job, "{") {
			job = "{" + job + "}"
		}
		if _, _, err := Script([]byte("jobs: {a: "+job+"}"), "", nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want %q", c.job, err, c.want)
		}
	}
	if _, _, err := Script([]byte("jobs: {a: {}, b: {}}"), "c", nil); err == nil || !strings.Contains(err.Error(), "a, b") {
		t.Errorf("unknown job: %v", err)
	}
}

func TestMatrixIncludeAndExclude(t *testing.T) {
	// The example of the GitHub docs, with an exclude.
	yml := `
jobs:
  a:
    strategy:
      matrix:
        fruit: [apple, pear]
        animal: [cat, dog]
        exclude: [{fruit: pear, animal: dog}]
        include:
          - {color: green}
          - {color: pink, animal: cat}
          - {fruit: banana}
          - {fruit: banana, animal: cat}
    steps: [{run: "echo ${{ matrix.fruit }} ${{ matrix.animal }} ${{ matrix.color }}"}]
`
	for want, m := range map[string]map[string]string{
		"apple cat pink":  {"fruit": "apple", "animal": "cat"},
		"apple dog green": {"animal": "dog"},
		"pear cat pink":   {"fruit": "pear"},
		"banana cat":      {"fruit": "banana", "animal": "cat"},
	} {
		if out, _, _ := run(t, yml, "a", m); strings.TrimSpace(out) != want {
			t.Errorf("%v: got %q, want %q", m, out, want)
		}
	}
	if _, _, err := Script([]byte(yml), "a", map[string]string{"fruit": "pear", "animal": "dog"}); err == nil {
		t.Error("an excluded leg ran")
	}
}

func TestExpressions(t *testing.T) {
	for cond, want := range map[string]string{
		"":                                    onSuccess,
		"true && !false":                      onSuccess,
		"!cancelled()":                        onEachState,
		"success() || failure()":              onEachState,
		"always() && vars.X == 'y'":           never,
		"vars.X == ''":                        onSuccess,
		"github.event_name == 'PULL_request'": onSuccess,
		"1 == '1' && 'a' != 1":                onSuccess,
		"false || false && true":              never,
		"!(true && false)":                    onSuccess,
		"!true == false":                      onSuccess,
		"vars.X || 'it''s'":                   onSuccess,
	} {
		if got, err := (&env{}).when(cond); err != nil || got != want {
			t.Errorf("if: %s runs on %q (%v), want %q", cond, got, err, want)
		}
	}
	for _, bad := range []string{"", "1 2", "(true", "a &&", "== 1", "matrix[0]", "success(1)", "always"} {
		if v, err := (&env{}).eval(bad); err == nil {
			t.Errorf("%q gives %v, want an error", bad, v)
		}
	}
}
