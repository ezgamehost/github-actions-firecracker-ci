package service_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

type localAPI struct {
	server        *httptest.Server
	jobs          atomic.Bool
	registrations atomic.Int32
	scanned       chan struct{}
	removed       chan struct{}
	name          atomic.Value
}

func newAPI(t *testing.T) *localAPI {
	api := &localAPI{scanned: make(chan struct{}, 1), removed: make(chan struct{}, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/octo/project", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(
			w,
			`{"private":true,"id":71,"owner":{"id":19},"full_name":"octo/project"}`,
		)
	})
	mux.HandleFunc("POST /app/installations/45/access_tokens",
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":"app-token","expires_at":"%s"}`,
				time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
		})
	const actions = "/repos/octo/project/actions/"
	mux.HandleFunc("GET "+actions+"runs", api.runs)
	mux.HandleFunc(
		"GET "+actions+"runs/12/attempts/1/jobs",
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"jobs":[%s]}`, workflowJob("queued"))
		},
	)
	mux.HandleFunc("GET "+actions+"jobs/32", func(w http.ResponseWriter, _ *http.Request) {
		status := "completed"
		if api.jobs.Load() {
			status = "queued"
		}
		_, _ = fmt.Fprint(w, workflowJob(status))
	})
	mux.HandleFunc("POST "+actions+"runners/generate-jitconfig", api.create)
	mux.HandleFunc("GET "+actions+"runners", api.lookup)
	mux.HandleFunc("DELETE "+actions+"runners/142", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		select {
		case api.removed <- struct{}{}:
		default:
		}
	})
	api.server = httptest.NewTLSServer(mux)
	t.Cleanup(api.server.Close)
	return api
}

func workflowJob(status string) string {
	return fmt.Sprintf(
		`{"id":32,"run_id":12,"run_attempt":1,"status":"%s","labels":["FC-TEST"]}`,
		status,
	)
}

func (api *localAPI) runs(w http.ResponseWriter, req *http.Request) {
	if req.URL.Query().Get("status") == "in_progress" && api.jobs.Load() {
		_, _ = fmt.Fprint(w, `{"total_count":1,"workflow_runs":[{"id":12,"run_attempt":1}]}`)
		return
	}
	_, _ = fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
	if req.URL.Query().Get("status") == "requested" {
		select {
		case api.scanned <- struct{}{}:
		default:
		}
	}
}

func (api *localAPI) create(w http.ResponseWriter, req *http.Request) {
	var registration struct {
		Name   string   `json:"name"`
		Group  int      `json:"runner_group_id"`
		Labels []string `json:"labels"`
	}
	if json.NewDecoder(req.Body).Decode(&registration) != nil ||
		registration.Group != 1 || registration.Name == "" || len(registration.Labels) != 2 {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	api.registrations.Add(1)
	api.jobs.Store(false)
	api.name.Store(registration.Name)
	w.WriteHeader(http.StatusCreated)
	_, _ = fmt.Fprintf(w, `{"runner":{"id":142,"name":%q},"encoded_jit_config":"guest-once-only"}`,
		registration.Name)
}

func (api *localAPI) lookup(w http.ResponseWriter, req *http.Request) {
	if req.URL.Query().Get("name") != api.name.Load() {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, _ = fmt.Fprintf(w, `{"runners":[{"id":142,"name":%q,"busy":false}]}`, api.name.Load())
}

// Route only the documented GitHub API host to the local HTTPS fixture.
func (api *localAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "api.github.com" || req.Header.Get("Authorization") == "" {
		return nil, fmt.Errorf("unexpected API request to %q", req.URL.Host)
	}
	target, err := url.Parse(api.server.URL)
	if err != nil {
		return nil, err
	}
	local := req.Clone(req.Context())
	local.URL.Host = target.Host
	return api.server.Client().Transport.RoundTrip(local)
}
