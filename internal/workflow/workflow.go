// Package workflow turns one job of a GitHub Actions workflow into a bash
// script, so that packmule run can run it before a push.
package workflow

import (
	"cmp"
	_ "embed"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// stepRunner defines the step function that the script calls for each step.
//
//go:embed steps.sh
var stepRunner string

// preparing are the actions that only prepare a job or keep its files. The
// build box has the checkout, the caches and its own tools already.
var preparing = []string{
	"actions/cache", "actions/checkout", "actions/setup-go", "actions/setup-java", "actions/setup-node",
	"actions/setup-python", "actions/upload-artifact", "astral-sh/setup-uv", "oven-sh/setup-bun", "pnpm/action-setup",
}

var shells = map[string]string{
	"":     "bash -e",
	"bash": "bash --noprofile --norc -eo pipefail",
	"sh":   "sh -e",
}

var onlyGitRe = regexp.MustCompile(`^(\s*git [^;&|\n]*(\n|$))+$`)

type defaults struct {
	Run struct {
		Shell string `yaml:"shell"`
		Dir   string `yaml:"working-directory"`
	} `yaml:"run"`
}

type file struct {
	Env      map[string]string `yaml:"env"`
	Defaults defaults          `yaml:"defaults"`
	Jobs     map[string]job    `yaml:"jobs"`
}

type job struct {
	Uses      string            `yaml:"uses"`
	RunsOn    yaml.Node         `yaml:"runs-on"`
	Container yaml.Node         `yaml:"container"`
	Services  yaml.Node         `yaml:"services"`
	Env       map[string]string `yaml:"env"`
	Defaults  defaults          `yaml:"defaults"`
	Strategy  struct {
		Matrix yaml.Node `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []step `yaml:"steps"`
}

type step struct {
	Name     string            `yaml:"name"`
	If       string            `yaml:"if"`
	Uses     string            `yaml:"uses"`
	With     map[string]string `yaml:"with"`
	Run      string            `yaml:"run"`
	Shell    string            `yaml:"shell"`
	Dir      string            `yaml:"working-directory"`
	Env      map[string]string `yaml:"env"`
	Continue string            `yaml:"continue-on-error"`
}

// Script returns a bash script that runs the steps of a job, and notes on what
// differs from a run on GitHub. It returns an error when the job needs
// something that a build box cannot do, so that a pass never hides it.
func Script(data []byte, jobName string, matrix map[string]string) (script string, notes []string, err error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return "", nil, err
	}
	shortenFloats(&doc)
	var f file
	if err := doc.Decode(&f); err != nil {
		return "", nil, err
	}
	names := slices.Sorted(maps.Keys(f.Jobs))
	if jobName == "" && len(names) == 1 {
		jobName = names[0]
	}
	j, ok := f.Jobs[jobName]
	if !ok {
		return "", nil, fmt.Errorf("choose a job with --job: %s", strings.Join(names, ", "))
	}
	switch {
	case j.Uses != "":
		return "", nil, fmt.Errorf("job %s calls the workflow %s. Run a job of that workflow instead", jobName, j.Uses)
	case !j.Services.IsZero():
		return "", nil, fmt.Errorf("job %s needs services, which packmule run cannot start", jobName)
	case !j.Container.IsZero():
		return "", nil, fmt.Errorf("job %s needs a container, which packmule run cannot start", jobName)
	}
	leg, err := pickLeg(&j.Strategy.Matrix, matrix)
	if err != nil {
		return "", nil, fmt.Errorf("job %s: %w", jobName, err)
	}
	if on := runsOn(&j.RunsOn, leg); strings.Contains(on, "windows") || strings.Contains(on, "macos") {
		return "", nil, fmt.Errorf("job %s runs on %s, and build boxes run Linux", jobName, on)
	}

	e := &env{matrix: leg, vars: map[string]string{}}
	for _, m := range []map[string]string{f.Env, j.Env} {
		vals, _, err := e.expandAll(m)
		if err != nil {
			return "", nil, fmt.Errorf("env of job %s: %w", jobName, err)
		}
		maps.Copy(e.vars, vals)
	}
	var b strings.Builder
	b.WriteString(stepRunner)
	b.WriteString("job_env" + quoteEnv(e.vars) + "\n")

	jobVars := e.vars
	var skipped []string
	for i, s := range j.Steps {
		e.vars, e.envErrs = jobVars, nil
		name := s.Name
		if name == "" {
			name, _, _ = strings.Cut(strings.TrimSpace(s.Uses+s.Run), "\n")
		}
		if n, err := e.expand(name); err == nil {
			name = n
		}
		fail := func(err error) (string, []string, error) {
			return "", nil, fmt.Errorf("step %d of job %s (%s): %w", i+1, jobName, name, err)
		}
		// Like on GitHub, the condition of a step can read the env of the step.
		stepEnv, envErrs, envErr := e.expandAll(s.Env)
		e.vars = maps.Clone(jobVars)
		maps.Copy(e.vars, stepEnv)
		e.envErrs = envErrs
		when, err := e.when(s.If)
		if err != nil {
			return fail(err)
		}
		if when == never {
			skipped = append(skipped, fmt.Sprintf("%s (if: %s)", name, s.If))
			continue
		}
		if s.Uses != "" {
			action, _, _ := strings.Cut(s.Uses, "@")
			if !slices.Contains(preparing, action) {
				return fail(fmt.Errorf("packmule run cannot run the action %s", s.Uses))
			}
			if action == "actions/checkout" && s.With["repository"]+s.With["path"] != "" {
				return fail(fmt.Errorf("packmule run cannot check out another repository or path"))
			}
			skipped = append(skipped, action)
			continue
		}

		if envErr != nil {
			return fail(envErr)
		}
		// The build box has the submodules with their uncommitted changes, and
		// an update would put the committed files back.
		if strings.Contains(s.Run, "submodule update") {
			if !onlyGitRe.MatchString(strings.ReplaceAll(s.Run, "\\\n", "")) {
				return fail(fmt.Errorf("it updates submodules, which would drop their uncommitted changes, and does other work too"))
			}
			skipped = append(skipped, name)
			continue
		}
		run, err := e.expand(s.Run)
		if err != nil {
			return fail(err)
		}
		dir, err := e.expand(cmp.Or(s.Dir, j.Defaults.Run.Dir, f.Defaults.Run.Dir, "."))
		if err != nil {
			return fail(err)
		}
		sh := cmp.Or(s.Shell, j.Defaults.Run.Shell, f.Defaults.Run.Shell)
		shell, ok := shells[sh]
		if !ok {
			return fail(fmt.Errorf("packmule run cannot use the shell %q", sh))
		}
		soft := "stop"
		if c, err := e.expand(s.Continue); err != nil {
			return fail(err)
		} else if c == "true" {
			soft = "continue"
		}
		fmt.Fprintf(&b, "step %s %s %s %s %s %s%s\n", when, soft, quote(shell), quote(dir), quote(name), quote(run), quoteEnv(stepEnv))
		e.dynamic = e.dynamic || strings.Contains(s.Run, "GITHUB_ENV")
	}
	b.WriteString("exit \"$pm_failed\"\n")

	if len(skipped) > 0 {
		notes = append(notes, "skipping these steps: "+strings.Join(skipped, ", "))
	}
	if len(e.empty) > 0 {
		notes = append(notes, "only GitHub knows these values, so they are empty here: "+strings.Join(e.empty, ", "))
	}
	return b.String(), notes, nil
}

// shortenFloats makes 1.10 without quotes 1.1, like GitHub does.
func shortenFloats(n *yaml.Node) {
	if f, err := strconv.ParseFloat(n.Value, 64); err == nil && n.ShortTag() == "!!float" {
		n.Value = formatFloat(f)
	}
	for _, c := range n.Content {
		shortenFloats(c)
	}
}

func formatFloat(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func runsOn(n *yaml.Node, leg map[string]any) string {
	var labels []string
	if n.Kind == yaml.ScalarNode {
		labels = []string{n.Value}
	} else if n.Decode(&labels) != nil {
		return ""
	}
	// A label that cannot be worked out is the router's choice, such as
	// fromJSON(needs.route.outputs.runner).
	on, _ := (&env{matrix: leg}).expand(strings.Join(labels, " "))
	return strings.ToLower(on)
}

// pickLeg returns the one leg of the matrix that has the wanted values.
func pickLeg(n *yaml.Node, want map[string]string) (map[string]any, error) {
	if n.IsZero() {
		if len(want) > 0 {
			return nil, fmt.Errorf("it has no matrix")
		}
		return nil, nil
	}
	var m struct {
		Include []map[string]any `yaml:"include"`
		Exclude []map[string]any `yaml:"exclude"`
		Axes    map[string][]any `yaml:",inline"`
	}
	if err := n.Decode(&m); err != nil {
		return nil, fmt.Errorf("packmule run cannot work out its matrix: %w", err)
	}
	var legs []map[string]any
	if len(m.Axes) > 0 {
		legs = []map[string]any{{}}
	}
	for _, axis := range slices.Sorted(maps.Keys(m.Axes)) {
		var next []map[string]any
		for _, leg := range legs {
			for _, v := range m.Axes[axis] {
				l := maps.Clone(leg)
				l[axis] = v
				next = append(next, l)
			}
		}
		legs = next
	}
	legs = slices.DeleteFunc(legs, func(leg map[string]any) bool {
		return slices.ContainsFunc(m.Exclude, func(ex map[string]any) bool { return matches(leg, ex) })
	})
	// An include extends each leg whose axes it does not change, or is a new leg.
	combos := len(legs)
	for _, inc := range m.Include {
		axes := maps.Clone(inc)
		maps.DeleteFunc(axes, func(k string, _ any) bool { return m.Axes[k] == nil })
		used := false
		for _, leg := range legs[:combos] {
			if matches(leg, axes) {
				maps.Copy(leg, inc)
				used = true
			}
		}
		if !used {
			legs = append(legs, inc)
		}
	}

	var found []map[string]any
	var all []string
	for _, leg := range legs {
		if matches(leg, want) {
			found = append(found, leg)
		}
		var kv []string
		for _, k := range slices.Sorted(maps.Keys(leg)) {
			kv = append(kv, fmt.Sprintf("%s=%v", k, leg[k]))
		}
		all = append(all, strings.Join(kv, " "))
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("choose one leg of the matrix with --matrix KEY=VALUE:\n  %s", strings.Join(all, "\n  "))
	}
	return found[0], nil
}

func matches[V any](leg map[string]any, want map[string]V) bool {
	for k, v := range want {
		if got, ok := leg[k]; !ok || fmt.Sprint(got) != fmt.Sprint(v) {
			return false
		}
	}
	return true
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func quoteEnv(m map[string]string) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(m)) {
		b.WriteString(" " + quote(k+"="+m[k]))
	}
	return b.String()
}
