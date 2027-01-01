package github_test

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

const (
	jitRequest = `{"name":"fc-42","labels":["linux","fc-build"],"runner_group_id":47}`
	jitBody    = `{"runner":{"id":85,"name":"fc-42"},"encoded_jit_config":"sensitive"}`
	listBody   = `{"runners":[{"id":85,"name":"fc-42","busy":false}]}`
)

func registration(t *testing.T, scope, token string) exchange {
	t.Helper()
	return exchange{
		route:  "POST " + scope + runnersPath + "/generate-jitconfig",
		status: 201,
		body:   jitBody,
		check: func(_ http.ResponseWriter, r *http.Request) {
			expectBody(t, r, jitRequest)
			expectToken(t, r, token)
		},
	}
}

func TestRepositoryRunnerWithRotatedPAT(t *testing.T) {
	auth := pat(t)
	repo := get(repoPath, privateRepo)
	before := repo
	before.check = func(_ http.ResponseWriter, r *http.Request) {
		expectToken(t, r, "example-pat")
	}

	path := repoPath + runnersPath
	first := get(path, `{"runners":[{"id":84,"name":"fc-420","busy":true}]}`)
	first.check = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("name") != "fc-42" || r.URL.Query().Get("per_page") != "100" {
			t.Error("lookup must filter by the reserved runner name")
		}
		w.Header().Set("Link", `<https://api.github.com/next>; rel="next"`)
	}

	api := replay(t, auth, before,
		repo, registration(t, repoPath, "changed"),
		repo, first, get(path, listBody),
		repo, exchange{route: "DELETE " + path + "/85", status: 204},
		repo, get(path, `{"runners":[]}`),
	)
	ctx := t.Context()
	pool := repositoryPool()
	items, err := api.Resolve(ctx, pool)
	if err != nil || len(items) != 1 || items[0] != repository() {
		t.Fatalf("resolve repository: %v %v", items, err)
	}
	if err := os.WriteFile(auth.PATFile, []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	registrar := api.Registrar(pool)
	jit, err := registrar.Register(ctx, "fc-42")
	if err != nil || jit.ID != 85 || jit.Encoded != "sensitive" {
		t.Fatalf("register runner: %v", err)
	}
	remote, err := registrar.Find(ctx, "fc-42")
	if err != nil || remote != (runner.Remote{ID: jit.ID, Name: "fc-42"}) {
		t.Fatalf("find runner: %v %v", remote, err)
	}
	if err := registrar.Remove(ctx, remote.ID); err != nil {
		t.Fatal(err)
	}
	gone, err := registrar.Find(ctx, "fc-42")
	if err != nil || gone.ID != 0 {
		t.Fatalf("runner still listed: %v %v", gone, err)
	}
}

func TestNoReplayOfUncertainRegistration(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"lost connection", 0, ""},
		{"upstream error", 503, "sensitive"},
		{"expired PAT", 401, "sensitive"},
		{"broken response", 201, "sensitive"},
		{"wrong name", 201, strings.ReplaceAll(jitBody, "fc-42", "fc-72")},
		{"no runner ID", 201, `{"encoded_jit_config":"sensitive"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			post := registration(t, repoPath, "example-pat")
			post.status = test.status
			post.body = test.body
			if test.status == 0 {
				post.check = func(http.ResponseWriter, *http.Request) {
					panic(http.ErrAbortHandler)
				}
			}
			api := replay(t, pat(t), get(repoPath, privateRepo), post)
			jit, err := api.Registrar(repositoryPool()).Register(t.Context(), "fc-42")
			if err == nil || strings.Contains(err.Error(), "sensitive") || jit.Encoded != "" {
				t.Error("registration failure accepted or exposed secret material")
			}
		})
	}
}

func TestDeletionRequiresVerifiedAbsence(t *testing.T) {
	path := orgPath + runnersPath
	org := get(orgPath, orgBody)
	remove := exchange{route: "DELETE " + path + "/85", status: 404}
	denied := exchange{route: "GET " + path, status: 404}
	for _, test := range []struct {
		name    string
		list    exchange
		removed bool
	}{
		{"removed by GitHub", get(path, `{"runners":[]}`), true},
		{"only others remain", get(path, `{"runners":[{"id":84,"name":"other"}]}`), true},
		{"still registered", get(path, listBody), false},
		{"authorization lost", denied, false},
		{"invalid response", get(path, `{}`), false},
		{"truncated response", get(path, `{"total_count":1,"runners":[]}`), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := replay(t, pat(t), org, remove, org, test.list)
			err := api.Registrar(organizationPool()).Remove(t.Context(), 85)
			if (err == nil) != test.removed {
				t.Errorf("removed = %t, error = %v", test.removed, err)
			}
		})
	}
}

func TestAmbiguousLookupCannotAuthorizeCleanup(t *testing.T) {
	for _, body := range []string{
		`{}`,
		`{"runners":[{"id":85,"name":"fc-42"}]}`,
		`{"runners":[{"id":85,"busy":false}]}`,
		`{"runners":[{"id":0,"name":"fc-42","busy":false}]}`,
		`{"runners":[{"id":1,"name":"fc-42","busy":false},{"id":2,"name":"fc-42","busy":true}]}`,
	} {
		api := replay(t, pat(t), get(repoPath, privateRepo), get(repoPath+runnersPath, body))
		remote, err := api.Registrar(repositoryPool()).Find(t.Context(), "fc-42")
		if err == nil || remote.ID != 0 {
			t.Error("unverified remote runner accepted")
		}
	}
}

func TestInterruptedJITResponseIsNotReplayed(t *testing.T) {
	post := registration(t, orgPath, "example-pat")
	post.check = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "999")
	}
	api := replay(t, pat(t), get(orgPath, orgBody), post)
	jit, err := api.Registrar(organizationPool()).Register(t.Context(), "fc-42")
	if err == nil || strings.Contains(err.Error(), "sensitive") || jit.Encoded != "" {
		t.Error("truncated HTTPS response was accepted or disclosed")
	}
}
