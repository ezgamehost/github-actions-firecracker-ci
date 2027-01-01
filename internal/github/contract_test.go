package github_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/github"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

const (
	privateRepo = `{"id":104,"owner":{"id":9},"full_name":"acme/build","private":true}`
	orgBody     = `{"id":9,"login":"acme"}`
	repoPath    = "/repos/acme/build"
	orgPath     = "/orgs/acme"
	runnersPath = "/actions/runners"
)

func repositoryPool() config.Pool {
	return config.Pool{
		Repository:    &config.Repository{Name: "acme/build", OwnerID: 9, ID: 104},
		Labels:        []string{"linux", "fc-build"},
		RunnerGroupID: 47,
	}
}

func organizationPool() config.Pool {
	pool := repositoryPool()
	pool.Repository = nil
	pool.Organization = &config.Organization{Name: "acme", ID: 9}
	pool.RepositoryIDs = []int64{104}
	return pool
}

func repository() runner.Repository {
	return runner.Repository{Name: "acme/build", OwnerID: 9, ID: 104}
}

func secret(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func pat(t *testing.T) config.Credential {
	t.Helper()
	return config.Credential{PATFile: secret(t, "example-pat\n")}
}

// Each transcript is a complete sequence of HTTPS exchanges at the public API
// boundary. An extra request, redirect or replay fails the contract.
type exchange struct {
	route  string
	status int
	body   string
	check  func(http.ResponseWriter, *http.Request)
}

func get(path, body string) exchange {
	return exchange{route: "GET " + path, status: 200, body: body}
}

func replay(t *testing.T, auth config.Credential, steps ...exchange) *github.Client {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index := int(requests.Add(1)) - 1
		if index >= len(steps) || steps[index].route != r.Method+" "+r.URL.Path {
			t.Errorf("unexpected request %d: %s %s", index+1, r.Method, r.URL)
			w.WriteHeader(500)
			return
		}
		step := steps[index]
		if r.Host != "api.github.com" || r.Header.Get("Accept") != "application/vnd.github+json" ||
			r.Header.Get(
				"X-GitHub-Api-Version",
			) != "2026-03-10" || r.Header.Get("Authorization") == "" {
			t.Errorf("request %d omitted a required GitHub REST header", index+1)
		}
		if step.check != nil {
			step.check(w, r)
		}
		w.WriteHeader(step.status)
		_, _ = fmt.Fprint(w, step.body)
	}))
	t.Cleanup(func() {
		server.Close()
		if got := int(requests.Load()); got != len(steps) {
			t.Errorf("observed %d requests, expected %d", got, len(steps))
		}
	})

	client := server.Client()
	transport := client.Transport.(*http.Transport)
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "api.github.com:443" {
			t.Errorf("unexpected destination %s", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	api, err := github.NewClient(auth, client)
	if err != nil {
		t.Fatal(err)
	}
	return api
}

func expectBody(t *testing.T, req *http.Request, expected string) {
	t.Helper()
	var got, want any
	if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
		t.Errorf("invalid request body: %v", err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Errorf("invalid fixture: %v", err)
	}
	if !reflect.DeepEqual(got, want) || req.Header.Get("Content-Type") != "application/json" {
		t.Errorf("unexpected JSON for %s", req.URL.Path)
	}
}

func expectToken(t *testing.T, req *http.Request, value string) {
	t.Helper()
	if req.Header.Get("Authorization") != "Bearer "+value {
		t.Errorf("incorrect credential sent to %s", req.URL.Path)
	}
}
