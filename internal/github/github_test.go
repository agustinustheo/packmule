package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func fakeAPI(t *testing.T, routes map[string]func(w http.ResponseWriter, r *http.Request)) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"message":"Bad credentials"}`)
			return
		}
		key := r.Method + " " + r.URL.Path
		h, ok := routes[key]
		if !ok {
			w.WriteHeader(404)
			fmt.Fprintf(w, `{"message":"no route %s"}`, key)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL, Token: func(context.Context) (string, error) { return "tok", nil }}
}

func TestGenerateJITConfig(t *testing.T) {
	c := fakeAPI(t, map[string]func(http.ResponseWriter, *http.Request){
		"POST /repos/acme/app/actions/runners/generate-jitconfig": func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			if body["name"] != "host1-ci-1-1-99" || body["runner_group_id"].(float64) != 1 || len(body["labels"].([]any)) != 2 {
				t.Errorf("request body = %v", body)
			}
			w.WriteHeader(201)
			fmt.Fprint(w, `{"runner":{"id":7,"name":"host1-ci-1-1-99"},"encoded_jit_config":"QUJD"}`)
		},
	})
	jit, err := c.GenerateJITConfig(context.Background(), "repos/acme/app", "host1-ci-1-1-99", []string{"self-hosted", "packmule"}, 1, "_work")
	if err != nil {
		t.Fatal(err)
	}
	if jit.Runner.ID != 7 || jit.EncodedJITConfig != "QUJD" {
		t.Fatalf("%+v", jit)
	}
}

func TestAPIErrorCarriesStatus(t *testing.T) {
	c := fakeAPI(t, map[string]func(http.ResponseWriter, *http.Request){
		"DELETE /repos/acme/app/actions/runners/5": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(422)
			fmt.Fprint(w, `{"message":"Bad request - Runner is busy"}`)
		},
	})
	err := c.DeleteRunner(context.Background(), "repos/acme/app", 5)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 422 || !strings.Contains(err.Error(), "Runner is busy") {
		t.Fatalf("err = %v", err)
	}
}

func TestQueuedJobsLooksAtInProgressRuns(t *testing.T) {
	c := fakeAPI(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /repos/acme/app/actions/runs": func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("status") {
			case "queued":
				fmt.Fprint(w, `{"workflow_runs":[{"id":1,"status":"queued"}]}`)
			case "in_progress":
				fmt.Fprint(w, `{"workflow_runs":[{"id":2,"status":"in_progress"}]}`)
			}
		},
		"GET /repos/acme/app/actions/runs/1/jobs": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"jobs":[{"id":10,"status":"queued","labels":["self-hosted","packmule"]}]}`)
		},
		"GET /repos/acme/app/actions/runs/2/jobs": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"jobs":[{"id":20,"status":"completed","labels":["ubuntu-latest"]},{"id":21,"status":"queued","labels":["self-hosted","packmule"]},{"id":22,"status":"in_progress","labels":["self-hosted"]}]}`)
		},
	})
	jobs, err := c.QueuedJobs(context.Background(), "acme/app", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[0].ID != 10 || jobs[1].ID != 21 {
		t.Fatalf("jobs = %+v", jobs)
	}
}

func TestListRunnersPages(t *testing.T) {
	c := fakeAPI(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /orgs/acme/actions/runners": func(w http.ResponseWriter, r *http.Request) {
			page := r.URL.Query().Get("page")
			var rs []string
			n := 100
			if page == "2" {
				n = 3
			}
			for i := 0; i < n; i++ {
				rs = append(rs, fmt.Sprintf(`{"id":%s%d,"name":"r","status":"online"}`, page, i))
			}
			fmt.Fprintf(w, `{"total_count":103,"runners":[%s]}`, strings.Join(rs, ","))
		},
	})
	rs, err := c.ListRunners(context.Background(), "orgs/acme")
	if err != nil || len(rs) != 103 {
		t.Fatalf("got %d runners, %v", len(rs), err)
	}
}

func TestMatchesLabels(t *testing.T) {
	runner := []string{"self-hosted", "linux", "x64", "packmule"}
	cases := []struct {
		job  []string
		want bool
	}{
		{[]string{"self-hosted", "packmule"}, true},
		{[]string{"Self-Hosted", "PACKMULE"}, true},
		{[]string{"self-hosted", "gpu"}, false},
		{[]string{"ubuntu-latest"}, false},
		{nil, false},
	}
	for _, c := range cases {
		if got := MatchesLabels(c.job, runner); got != c.want {
			t.Errorf("MatchesLabels(%v) = %v", c.job, got)
		}
	}
}

func TestTokenSourcePrefersEnv(t *testing.T) {
	t.Setenv("PACKMULE_TEST_TOKEN", " abc ")
	tok, err := TokenSource("PACKMULE_TEST_TOKEN", []string{"false"})(context.Background())
	if err != nil || tok != "abc" {
		t.Fatalf("tok = %q, %v", tok, err)
	}
	t.Setenv("PACKMULE_TEST_TOKEN", "")
	tok, err = TokenSource("PACKMULE_TEST_TOKEN", []string{"echo", "fromcmd"})(context.Background())
	if err != nil || tok != "fromcmd" {
		t.Fatalf("tok = %q, %v", tok, err)
	}
	if _, err := TokenSource("PACKMULE_TEST_TOKEN", []string{"false"})(context.Background()); err == nil {
		t.Fatal("a failing token command must be an error")
	}
}

func TestFileSHAsReadsOneListingPerFolder(t *testing.T) {
	calls := 0
	c := fakeAPI(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /repos/acme/app/contents": func(w http.ResponseWriter, r *http.Request) {
			calls++
			fmt.Fprint(w, `[{"name":"pnpm-lock.yaml","type":"file","sha":"aaa"},{"name":".nvmrc","type":"file","sha":"bbb"},{"name":"apps","type":"dir","sha":"ccc"}]`)
		},
		"GET /repos/acme/app/contents/.github/workflows": func(w http.ResponseWriter, r *http.Request) {
			calls++
			fmt.Fprint(w, `[{"name":"ci.yml","type":"file","sha":"ddd"}]`)
		},
		"GET /repos/acme/app": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"full_name":"acme/app"}`)
		},
	})
	got, err := c.FileSHAs(context.Background(), "acme/app", []string{"pnpm-lock.yaml", ".nvmrc", "apps", "missing", ".github/workflows/ci.yml", "gone/x"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"pnpm-lock.yaml": "aaa", ".nvmrc": "bbb", ".github/workflows/ci.yml": "ddd"}
	if fmt.Sprint(got) != fmt.Sprint(want) || calls != 2 {
		t.Fatalf("got %v with %d calls, want %v", got, calls, want)
	}
}

// A repository that does not exist, or that the token cannot read, is an
// error and not a repository without the warm files.
func TestFileSHAsFailsForAMissingRepository(t *testing.T) {
	c := fakeAPI(t, map[string]func(w http.ResponseWriter, r *http.Request){})
	if _, err := c.FileSHAs(context.Background(), "acme/gone", []string{"pnpm-lock.yaml"}); err == nil || !strings.Contains(err.Error(), "cannot read the repository acme/gone") {
		t.Fatalf("want an error for a missing repository, got %v", err)
	}
}

func TestBlobDecodesBase64(t *testing.T) {
	c := fakeAPI(t, map[string]func(w http.ResponseWriter, r *http.Request){
		"GET /repos/acme/app/git/blobs/aaa": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"content":"bG9j\nawo=\n","encoding":"base64","size":5}`)
		},
	})
	b, err := c.Blob(context.Background(), "acme/app", "aaa")
	if err != nil || string(b) != "lock\n" {
		t.Fatalf("blob = %q, %v", b, err)
	}
}
