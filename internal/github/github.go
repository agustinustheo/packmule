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

// PooledTransport returns an HTTP transport tuned for parallel API calls.
func PooledTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConns = 64
	t.MaxIdleConnsPerHost = 16
	t.IdleConnTimeout = 90 * time.Second
	return t
}

var defaultHTTPClient = &http.Client{Timeout: 30 * time.Second, Transport: PooledTransport()}

type etagEntry struct {
	etag string
	body []byte
}

// Client calls the GitHub REST API.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	Token   func(ctx context.Context) (string, error)

	etagMu sync.Mutex
	etags  map[string]etagEntry
}

// CachedTokenSource reads a bearer token from env or command, caching command output for 5m.
func CachedTokenSource(label, configField, env string, command []string, quiet bool, failHint string) func(ctx context.Context) (string, error) {
	var (
		mu     sync.Mutex
		cached string
		at     time.Time
	)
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

func TokenSource(env string, command []string) func(ctx context.Context) (string, error) {
	return CachedTokenSource("GitHub", "github.token_command", env, command, false,
		fmt.Sprintf(" Set %s or log in with `gh auth login`", env))
}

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
	return c.doOpts(ctx, method, path, body, out, false)
}

func (c *Client) doOpts(ctx context.Context, method, path string, body, out any, useETag bool) error {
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
	var cached etagEntry
	if useETag && method == http.MethodGet {
		c.etagMu.Lock()
		cached = c.etags[path]
		c.etagMu.Unlock()
		if cached.etag != "" {
			req.Header.Set("If-None-Match", cached.etag)
		}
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
	if resp.StatusCode == http.StatusNotModified && len(cached.body) > 0 {
		if out != nil {
			return json.Unmarshal(cached.body, out)
		}
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct{ Message string `json:"message"` }
		_ = json.Unmarshal(data, &e)
		if e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
		return &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: e.Message}
	}
	if useETag && method == http.MethodGet {
		if et := resp.Header.Get("ETag"); et != "" {
			c.etagMu.Lock()
			if c.etags == nil || len(c.etags) >= 256 {
				c.etags = map[string]etagEntry{}
			}
			c.etags[path] = etagEntry{etag: et, body: data}
			c.etagMu.Unlock()
		}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("GitHub %s %s: cannot read response: %w", method, path, err)
		}
	}
	return nil
}

type Runner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Busy   bool   `json:"busy"`
}

type JITConfig struct {
	Runner           Runner `json:"runner"`
	EncodedJITConfig string `json:"encoded_jit_config"`
}

func (c *Client) GenerateJITConfig(ctx context.Context, scope, name string, labels []string, group int, workFolder string) (*JITConfig, error) {
	body := map[string]any{"name": name, "runner_group_id": group, "labels": labels, "work_folder": workFolder}
	var out JITConfig
	if err := c.do(ctx, http.MethodPost, scope+"/actions/runners/generate-jitconfig", body, &out); err != nil {
		return nil, err
	}
	if out.EncodedJITConfig == "" {
		return nil, fmt.Errorf("GitHub returned an empty runner registration for %s", name)
	}
	return &out, nil
}

func (c *Client) GetRunner(ctx context.Context, scope string, id int64) (Runner, error) {
	var r Runner
	return r, c.do(ctx, http.MethodGet, fmt.Sprintf("%s/actions/runners/%d", scope, id), nil, &r)
}

func (c *Client) ListRunners(ctx context.Context, scope string) ([]Runner, error) {
	type pageResp struct {
		TotalCount int      `json:"total_count"`
		Runners    []Runner `json:"runners"`
	}
	var first pageResp
	if err := c.do(ctx, http.MethodGet, scope+"/actions/runners?per_page=100&page=1", nil, &first); err != nil {
		return nil, err
	}
	if len(first.Runners) < 100 || len(first.Runners) >= first.TotalCount {
		return first.Runners, nil
	}
	pages := min(20, (first.TotalCount+99)/100)
	rest := make([][]Runner, pages-1)
	errs := make([]error, pages-1)
	var wg sync.WaitGroup
	for p := 2; p <= pages; p++ {
		wg.Add(1)
		go func(page int) {
			defer wg.Done()
			var out pageResp
			errs[page-2] = c.do(ctx, http.MethodGet, fmt.Sprintf("%s/actions/runners?per_page=100&page=%d", scope, page), nil, &out)
			rest[page-2] = out.Runners
		}(p)
	}
	wg.Wait()
	all := first.Runners
	for i := range rest {
		if errs[i] != nil {
			return nil, errs[i]
		}
		all = append(all, rest[i]...)
	}
	return all, nil
}

func (c *Client) DeleteRunner(ctx context.Context, scope string, id int64) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("%s/actions/runners/%d", scope, id), nil, nil)
}

type Job struct {
	ID     int64    `json:"id"`
	Status string   `json:"status"`
	Labels []string `json:"labels"`
}

// QueuedJobs returns jobs waiting for a runner in repo using parallel ETag-cached requests.
func (c *Client) QueuedJobs(ctx context.Context, repo string, maxRuns int) ([]Job, error) {
	statuses := []string{"queued", "in_progress"}
	runLists := make([][]int64, len(statuses))
	listErrs := make([]error, len(statuses))
	var wg sync.WaitGroup
	for i, st := range statuses {
		wg.Add(1)
		go func(idx int, status string) {
			defer wg.Done()
			var runs struct {
				WorkflowRuns []struct{ ID int64 `json:"id"` } `json:"workflow_runs"`
			}
			q := url.Values{"status": {status}, "per_page": {fmt.Sprint(maxRuns)}}
			if err := c.doOpts(ctx, http.MethodGet, "repos/"+repo+"/actions/runs?"+q.Encode(), nil, &runs, true); err != nil {
				listErrs[idx] = err
				return
			}
			ids := make([]int64, len(runs.WorkflowRuns))
			for j, r := range runs.WorkflowRuns {
				ids[j] = r.ID
			}
			runLists[idx] = ids
		}(i, st)
	}
	wg.Wait()
	var runIDs []int64
	for i, ids := range runLists {
		if listErrs[i] != nil {
			return nil, listErrs[i]
		}
		runIDs = append(runIDs, ids...)
	}
	if len(runIDs) == 0 {
		return nil, nil
	}
	perRun := make([][]Job, len(runIDs))
	jobErrs := make([]error, len(runIDs))
	sem := make(chan struct{}, 8)
	for i, id := range runIDs {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, runID int64) {
			defer wg.Done()
			defer func() { <-sem }()
			var out struct{ Jobs []Job `json:"jobs"` }
			path := fmt.Sprintf("repos/%s/actions/runs/%d/jobs?filter=latest&per_page=100", repo, runID)
			if err := c.doOpts(ctx, http.MethodGet, path, nil, &out, true); err != nil {
				jobErrs[idx] = err
				return
			}
			for _, j := range out.Jobs {
				if j.Status == "queued" || j.Status == "waiting" || j.Status == "pending" {
					perRun[idx] = append(perRun[idx], j)
				}
			}
		}(i, id)
	}
	wg.Wait()
	var jobs []Job
	for i, js := range perRun {
		if jobErrs[i] != nil {
			return nil, jobErrs[i]
		}
		jobs = append(jobs, js...)
	}
	return jobs, nil
}

type Repository struct {
	Private bool `json:"private"`
}

func (c *Client) Repo(ctx context.Context, repo string) (*Repository, error) {
	var out Repository
	if err := c.do(ctx, http.MethodGet, "repos/"+repo, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) LatestRunnerVersion(ctx context.Context) (string, error) {
	var out struct{ TagName string `json:"tag_name"` }
	if err := c.do(ctx, http.MethodGet, "repos/actions/runner/releases/latest", nil, &out); err != nil {
		return "", err
	}
	return strings.TrimPrefix(out.TagName, "v"), nil
}

// MatchesLabels reports whether runnerLabels satisfies every label in jobLabels (case-insensitive).
func MatchesLabels(jobLabels, runnerLabels []string) bool {
	if len(jobLabels) == 0 {
		return false
	}
	for _, want := range jobLabels {
		if !slices.ContainsFunc(runnerLabels, func(have string) bool { return strings.EqualFold(have, want) }) {
			return false
		}
	}
	return true
}

// FileSHAs returns the blob SHA of each path on the default branch of repo.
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
		if err := c.doOpts(ctx, http.MethodGet, path, nil, &entries, true); err != nil {
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
				return nil, err
			}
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
