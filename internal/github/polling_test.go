package github_test

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

const (
	runsPath = repoPath + "/actions/runs"
	jobsPath = runsPath + "/7/attempts/2/jobs"
	jobPath  = repoPath + "/actions/jobs/34"

	emptyRuns = `{"total_count":0,"workflow_runs":[]}`
	activeRun = `{"total_count":1,"workflow_runs":[{"id":7,"run_attempt":2}]}`
	queued    = `{"id":34,"run_id":7,"run_attempt":2,"status":"queued","labels":["fc-build"]}`
	running   = `{"id":35,"run_id":7,"runner_id":125,"status":"in_progress"}`
)

func runList(t *testing.T, status, body string) exchange {
	t.Helper()
	step := get(runsPath, body)
	step.check = func(_ http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("status") != status || query.Get("per_page") != "100" {
			t.Errorf("unexpected run query %s", r.URL)
		}
	}
	return step
}

func activeRuns(t *testing.T) []exchange {
	t.Helper()
	return []exchange{
		get(repoPath, privateRepo),
		runList(t, "queued", `{"workflow_runs":[{"id":7,"run_attempt":1}]}`),
		runList(t, "in_progress", activeRun),
		runList(t, "waiting", emptyRuns),
		runList(t, "pending", emptyRuns),
		runList(t, "requested", emptyRuns),
	}
}

func TestReconcileAcrossRunAttemptsAndConditionalPages(t *testing.T) {
	first := get(jobsPath, `{"jobs":[`+queued+`]}`)
	first.check = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"job-page"`)
		// Only the next relation is trusted. Pagination must stay on github.com.
		w.Header().Set("Link", `<https://another.invalid/untrusted>; rel="next"`)
	}
	cached := exchange{route: first.route, status: 304}
	cached.check = func(_ http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != `"job-page"` {
			t.Error("missing conditional request")
		}
	}
	second := get(jobsPath, `{"jobs":[`+running+`]}`)
	second.check = func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "2" {
			t.Error("missing second page query")
		}
	}
	transcript := append(activeRuns(t), first, second)
	transcript = append(transcript, activeRuns(t)...)
	completed := strings.Replace(queued, "queued", "completed", 1)
	transcript = append(
		transcript,
		cached,
		second,
		get(repoPath, privateRepo),
		get(jobPath, completed),
	)
	api := replay(t, pat(t), transcript...)

	want := []runner.Job{
		{
			ID:           34,
			RepositoryID: 104,
			RunID:        7,
			RunAttempt:   2,
			Status:       "queued",
			Labels:       []string{"fc-build"},
		},
		{ID: 35, RepositoryID: 104, RunID: 7, RunAttempt: 2, Status: "in_progress", RunnerID: 125},
	}
	for range 2 {
		items, err := api.Scan(t.Context(), repository())
		if err != nil || !reflect.DeepEqual(items, want) {
			t.Fatalf("scan returned %v %v", items, err)
		}
	}
	job, err := api.Job(t.Context(), repository(), 34)
	if err != nil || job.Status != "completed" || job.ID != 34 {
		t.Errorf("refresh returned %v %v", job, err)
	}
}

func TestSplitRunSearchAtGitHubLimit(t *testing.T) {
	capped := runList(t, "queued", `{"total_count":1000,"workflow_runs":[]}`)
	queries := make(chan string, 2)
	window := get(runsPath, emptyRuns)
	window.check = func(_ http.ResponseWriter, r *http.Request) {
		queries <- r.URL.Query().Get("created")
	}

	steps := activeRuns(t)
	transcript := []exchange{steps[0], capped, window, window}
	transcript = append(transcript, steps[2:]...)
	transcript = append(transcript, get(jobsPath, `{"jobs":[`+queued+`]}`))
	api := replay(t, pat(t), transcript...)
	jobs, err := api.Scan(t.Context(), repository())
	if err != nil || len(jobs) != 1 || len(queries) != 2 {
		t.Fatalf("search result = %v, ranges = %v, error = %v", jobs, len(queries), err)
	}
	ranges := []string{<-queries, <-queries}
	_, left, _ := strings.Cut(ranges[0], "..")
	right, _, _ := strings.Cut(ranges[1], "..")
	end, err := time.Parse(time.RFC3339, left)
	if err != nil || end.Add(time.Second).Format(time.RFC3339) != right {
		t.Errorf("ranges must be contiguous with no overlap: %v", ranges)
	}
}

func TestScanDiscardsPartialFindings(t *testing.T) {
	first := get(jobsPath, `{"jobs":[`+queued+`]}`)
	first.check = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", `<https://api.github.com/jobs?page=2>; rel="next"`)
	}
	for _, ending := range []exchange{
		{route: first.route, status: 403},
		get(jobsPath, `{}`),
		get(jobsPath, `{"jobs":[{"id":99,"run_id":6,"status":"queued"}]}`),
	} {
		api := replay(t, pat(t), append(activeRuns(t), first, ending)...)
		jobs, err := api.Scan(t.Context(), repository())
		if err == nil || len(jobs) != 0 {
			t.Errorf("partial result = %v, error = %v", jobs, err)
		}
	}
}

func TestRejectUnconfirmedDemand(t *testing.T) {
	repo := get(repoPath, privateRepo)
	for _, invalid := range []string{`{}`, `{"workflow_runs":[{"id":7}]}`} {
		api := replay(t, pat(t), repo, get(runsPath, invalid))
		if _, err := api.Scan(t.Context(), repository()); err == nil {
			t.Errorf("accepted invalid run list %s", invalid)
		}
	}
	for _, invalid := range []exchange{
		get(jobPath, `{"id":999,"run_id":7,"status":"queued"}`),
		{route: "GET " + jobPath, status: 404},
	} {
		api := replay(t, pat(t), repo, invalid)
		if _, err := api.Job(t.Context(), repository(), 34); err == nil {
			t.Error("unverified job accepted")
		}
	}
}

func TestDistinguishJobRemovalFromRepositoryAccessLoss(t *testing.T) {
	missingRepo := exchange{route: "GET " + repoPath, status: http.StatusNotFound}
	missingJob := exchange{route: "GET " + jobPath, status: http.StatusNotFound}
	denied := replay(t, pat(t), missingRepo)
	if _, err := denied.Job(
		t.Context(),
		repository(),
		34,
	); err == nil ||
		errors.Is(err, runner.ErrJobUnavailable) {
		t.Fatal("repository access loss must pause work on the whole scope")
	}
	authorized := replay(t, pat(t), get(repoPath, privateRepo), missingJob)
	if _, err := authorized.Job(
		t.Context(),
		repository(),
		34,
	); !errors.Is(
		err,
		runner.ErrJobUnavailable,
	) {
		t.Fatalf("job removal should affect only its own demand: %v", err)
	}
}
