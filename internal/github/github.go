// Package github is the small part of the GitHub REST API that packmule uses.
package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

// Client calls the GitHub REST API.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	// Token returns the API token. It is called before each request so a
	// rotated token is picked up.
	Token func(ctx context.Context) (string, error)
}

// CachedTokenSource reads a bearer token from env or by running command,
// caching the command output for five minutes. When quiet is true, command
// stderr and arguments are omitted from errors.
func CachedTokenSource(label, configField, env string, command []string, quiet bool, failHint string) func(ctx context.Context) (string, error) {
	var mu sync.Mutex
	var cached string
	var at time.Time
	return func(ctx context.Context) (string, error) {
		if env != "" {
			if v := strings.TrimSpace(os.Getenv(env)); v != "" {
				return v, nil
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if cached != "" && time.Since(at) < 5*time.Minute {
			return cached, nil
		}
		if len(command) == 0 {
			return "", fmt.Errorf("no %s token: set %s or %s", label, env, configField)
		}
		c := exec.CommandContext(ctx, command[0], command[1:]...)
		var stderr bytes.Buffer
		if quiet {
			c.Stderr = io.Discard
		} else {
			c.Stderr = &stderr
		}
		out, err := c.Output()
		if err != nil {
			if quiet {
				return "", fmt.Errorf("no %s token: %s failed: %v", label, command[0], err)
			}
			return "", fmt.Errorf("no %s token: %s %s failed: %v %s.%s",
				label, command[0], strings.Join(command[1:], " "), err, strings.TrimSpace(stderr.String()), failHint)
		}
		tok := strings.TrimSpace(string(out))
		if tok == "" {
			cmdName := command[0]
			if !quiet {
				cmdName = strings.Join(command, " ")
			}
			return "", fmt.Errorf("no %s token: %s printed nothing", label, cmdName)
		}
		cached, at = tok, time.Now()
		return tok, nil
	}
}

// TokenSource finds a token in an environment variable, or else by running a
// command such as `gh auth token`. It caches the token for five minutes.
func TokenSource(env string, command []string) func(ctx context.Context) (string, error) {
	return CachedTokenSource("GitHub", "github.token_command", env, command, false,
		fmt.Sprintf(" Set %s or log in with `gh auth login`", env))
}

var defaultHTTPClient = &http.Client{Timeout: 30 * time.Second}

// APIError is a GitHub response with an error status.
type APIError struct {
	Method, Path string
	Status       int
	Message      string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("GitHub %s %s: %d %s", e.Method, e.Path, e.Status, e.Message)
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	tok, err := c.Token(ctx)
	if err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+"/"+strings.TrimPrefix(path, "/"), rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "packmule")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = defaultHTTPClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("GitHub %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
		return &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: e.Message}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("GitHub %s %s: cannot read response: %w", method, path, err)
		}
	}
	return nil
}

// Runner is a registered self-hosted runner.
type Runner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Busy   bool   `json:"busy"`
}

// JITConfig is a just-in-time runner registration.
type JITConfig struct {
	Runner           Runner `json:"runner"`
	EncodedJITConfig string `json:"encoded_jit_config"`
}

// GenerateJITConfig registers a single-use runner. Scope is "repos/o/r" or "orgs/o".
func (c *Client) GenerateJITConfig(ctx context.Context, scope, name string, labels []string, group int, workFolder string) (*JITConfig, error) {
	body := map[string]any{
		"name":            name,
		"runner_group_id": group,
		"labels":          labels,
		"work_folder":     workFolder,
	}
	var out JITConfig
	if err := c.do(ctx, http.MethodPost, scope+"/actions/runners/generate-jitconfig", body, &out); err != nil {
		return nil, err
	}
	if out.EncodedJITConfig == "" {
		return nil, fmt.Errorf("GitHub returned an empty runner registration for %s", name)
	}
	return &out, nil
}

// GetRunner checks a known registration without enumerating the whole fleet.
func (c *Client) GetRunner(ctx context.Context, scope string, id int64) (Runner, error) {
	var r Runner
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/actions/runners/%d", scope, id), nil, &r)
	return r, err
}

// ListRunners returns all self-hosted runners of a scope.
func (c *Client) ListRunners(ctx context.Context, scope string) ([]Runner, error) {
	var all []Runner
	for page := 1; page <= 20; page++ {
		var out struct {
			TotalCount int      `json:"total_count"`
			Runners    []Runner `json:"runners"`
		}
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("%s/actions/runners?per_page=100&page=%d", scope, page), nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Runners...)
		if len(out.Runners) < 100 || len(all) >= out.TotalCount {
			break
		}
	}
	return all, nil
}

// DeleteRunner removes a runner. GitHub refuses while the runner runs a job.
func (c *Client) DeleteRunner(ctx context.Context, scope string, id int64) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("%s/actions/runners/%d", scope, id), nil, nil)
}

// Job is a workflow job.
type Job struct {
	ID     int64    `json:"id"`
	Status string   `json:"status"`
	Labels []string `json:"labels"`
}

// QueuedJobs returns the jobs that wait for a runner in a repository. It looks
// at up to maxRuns queued and maxRuns in-progress runs, because a run with one
// finished job is in progress while its next job waits.
func (c *Client) QueuedJobs(ctx context.Context, repo string, maxRuns int) ([]Job, error) {
	var jobs []Job
	for _, status := range []string{"queued", "in_progress"} {
		var runs struct {
			WorkflowRuns []struct {
				ID int64 `json:"id"`
			} `json:"workflow_runs"`
		}
		q := url.Values{"status": {status}, "per_page": {fmt.Sprint(maxRuns)}}
		if err := c.do(ctx, http.MethodGet, "repos/"+repo+"/actions/runs?"+q.Encode(), nil, &runs); err != nil {
			return nil, err
		}
		for _, r := range runs.WorkflowRuns {
			var out struct {
				Jobs []Job `json:"jobs"`
			}
			path := fmt.Sprintf("repos/%s/actions/runs/%d/jobs?filter=latest&per_page=100", repo, r.ID)
			if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
				return nil, err
			}
			for _, j := range out.Jobs {
				if j.Status == "queued" || j.Status == "waiting" || j.Status == "pending" {
					jobs = append(jobs, j)
				}
			}
		}
	}
	return jobs, nil
}

// Repository is the part of a repository packmule checks.
type Repository struct {
	Private bool `json:"private"`
}

// Repo returns a repository.
func (c *Client) Repo(ctx context.Context, repo string) (*Repository, error) {
	var out Repository
	if err := c.do(ctx, http.MethodGet, "repos/"+repo, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// LatestRunnerVersion returns the newest actions/runner release, such as "2.330.0".
func (c *Client) LatestRunnerVersion(ctx context.Context) (string, error) {
	var out struct {
		TagName string `json:"tag_name"`
	}
	if err := c.do(ctx, http.MethodGet, "repos/actions/runner/releases/latest", nil, &out); err != nil {
		return "", err
	}
	return strings.TrimPrefix(out.TagName, "v"), nil
}

// MatchesLabels reports whether a runner with these labels can take the job:
// every label the job asks for must be on the runner. GitHub compares labels
// without regard to case.
func MatchesLabels(jobLabels, runnerLabels []string) bool {
	if len(jobLabels) == 0 {
		return false
	}
	have := map[string]bool{}
	for _, l := range runnerLabels {
		have[strings.ToLower(l)] = true
	}
	for _, l := range jobLabels {
		if !have[strings.ToLower(l)] {
			return false
		}
	}
	return true
}

// FileSHAs returns the blob SHA of each of paths on the default branch of
// repo. A path that is not a file there is missing from the map. It reads one
// folder listing per folder, not the files.
func (c *Client) FileSHAs(ctx context.Context, repo string, paths []string) (map[string]string, error) {
	dirs := map[string][]string{}
	for _, p := range paths {
		dir, name := "", p
		if i := strings.LastIndex(p, "/"); i >= 0 {
			dir, name = p[:i], p[i+1:]
		}
		dirs[dir] = append(dirs[dir], name)
	}
	out := map[string]string{}
	repoChecked := false
	for dir, names := range dirs {
		path := "repos/" + repo + "/contents"
		if dir != "" {
			segs := strings.Split(dir, "/")
			for i, s := range segs {
				segs[i] = url.PathEscape(s)
			}
			path += "/" + strings.Join(segs, "/")
		}
		var entries []struct {
			Name string `json:"name"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
		}
		if err := c.do(ctx, http.MethodGet, path, nil, &entries); err != nil {
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
				return nil, err
			}
			// A folder the branch does not have, or a repository that
			// does not exist or that the token cannot read.
			if dir == "" || !repoChecked {
				if err := c.do(ctx, http.MethodGet, "repos/"+repo, nil, &struct{}{}); err != nil {
					return nil, fmt.Errorf("cannot read the repository %s: %w", repo, err)
				}
				repoChecked = true
			}
			continue
		}
		found := 0
		for _, e := range entries {
			if e.Type == "file" && slices.Contains(names, e.Name) {
				found++
				p := e.Name
				if dir != "" {
					p = dir + "/" + e.Name
				}
				out[p] = e.SHA
			}
		}
		if len(entries) >= 1000 && found < len(names) {
			// The contents API lists at most 1,000 entries of a folder: a
			// file past them is not missing.
			where := dir
			if where == "" {
				where = "the root folder"
			}
			return nil, fmt.Errorf("%s of %s has 1,000 entries or more, so its warm files cannot be read", where, repo)
		}
	}
	return out, nil
}

// Blob returns the content of a Git blob of repo, at most 24 MiB.
func (c *Client) Blob(ctx context.Context, repo, sha string) ([]byte, error) {
	var out struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		Size     int64  `json:"size"`
	}
	if err := c.do(ctx, http.MethodGet, "repos/"+repo+"/git/blobs/"+url.PathEscape(sha), nil, &out); err != nil {
		return nil, err
	}
	if out.Encoding != "base64" {
		return nil, fmt.Errorf("GitHub blob %s of %s: encoding %q is not base64", sha, repo, out.Encoding)
	}
	if out.Size > 24<<20 {
		return nil, fmt.Errorf("GitHub blob %s of %s: %d bytes is more than 24 MiB", sha, repo, out.Size)
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("GitHub blob %s of %s: %w", sha, repo, err)
	}
	return data, nil
}
