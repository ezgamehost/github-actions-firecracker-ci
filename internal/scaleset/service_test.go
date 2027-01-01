package scaleset_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	sets   = "/_apis/runtime/runnerscalesets"
	agents = "/_apis/distributedtask/pools/0/agents"
	owned  = `{"id":12,"name":"fc-release","runnerGroupId":7,"labels":[{"name":"fc-release"}]}`
	agent  = `{"id":23,"name":"vm-1","runnerScaleSetId":12}`
	// The SDK reads the expiration claim from the service's admin token.
	admin     = "eyJhbGciOiJIUzI1NiJ9.eyJleHAiOjQxMDI0NDQ4MDB9.c2ln"
	sessionID = "a5138812-5259-4411-b206-82067a86642c"
)

// service handles the actual SDK's registration, session, queue and runner requests.
// The queue blocks until a test delivers a response or cancels the caller.
type service struct {
	faults       sync.Map
	t            *testing.T
	mux          *http.ServeMux
	scope        string
	identity     string
	grants       int
	token        string
	set          string
	creates      int
	sessions     int
	closes       int
	queue        chan response
	acquired     []string
	acked        []string
	jit          response
	jitRequests  int
	remote       string
	removals     int
	deleteStatus int
}

type response struct {
	status int
	body   string
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	if _, failed := s.faults.LoadAndDelete(req.Method + " " + req.URL.Path); failed {
		rec.WriteHeader(http.StatusServiceUnavailable)
	} else {
		s.mux.ServeHTTP(rec, req)
	}
	if req.Body != nil {
		_ = req.Body.Close()
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if rec.Code == 404 && rec.Body.String() == "404 page not found\n" {
		s.t.Errorf("unexpected SDK request %s %s", req.Method, req.URL.Path)
	}
	return rec.Result(), nil
}

func (s *service) authorize(req *http.Request, value string) {
	s.t.Helper()
	if req.Header.Get("Authorization") != value {
		s.t.Errorf("unexpected authorization for %s", req.URL.Path)
	}
}

func (s *service) authRoutes() {
	path := "/orgs/" + s.scope
	s.identity = `{"id":34,"login":"acme"}`
	if strings.Contains(s.scope, "/") {
		path = "/repos/" + s.scope
		s.identity = `{"id":56,"full_name":"acme/release","owner":{"id":34},"private":true}`
	}
	s.mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
		s.authorize(r, "Bearer "+s.token)
		_, _ = io.WriteString(w, s.identity)
	})
	s.mux.HandleFunc("POST /app/installations/42/access_tokens",
		func(w http.ResponseWriter, r *http.Request) {
			token := r.Header.Get("Authorization")
			if !strings.HasPrefix(token, "Bearer ") || strings.Count(token, ".") != 2 {
				s.t.Error("missing GitHub App bearer JWT")
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"token":"installation","expires_at":"2100-01-01T00:00:00Z"}`)
		})
	s.mux.HandleFunc("POST "+path+"/actions/runners/registration-token",
		func(w http.ResponseWriter, r *http.Request) {
			s.grants++
			s.authorize(r, "Bearer "+s.token)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"token":"registration"}`)
		})
	s.mux.HandleFunc("POST /actions/runner-registration",
		func(w http.ResponseWriter, r *http.Request) {
			s.authorize(r, "RemoteAuth registration")
			var body struct{ URL string }
			if json.NewDecoder(r.Body).Decode(&body) != nil ||
				body.URL != "https://github.com/"+s.scope {
				s.t.Error("unexpected registration scope")
			}
			_, _ = fmt.Fprintf(
				w,
				`{"url":"https://tenant.actions.githubusercontent.com","token":%q}`,
				admin,
			)
		})
}

func (s *service) setRoutes() {
	s.mux.HandleFunc("GET "+sets, func(w http.ResponseWriter, r *http.Request) {
		s.authorize(r, "Bearer "+admin)
		query := r.URL.Query()
		if query.Get("runnerGroupId") != "7" || query.Get("name") != "fc-release" {
			s.t.Error("scale set lookup missed group or name")
		}
		writeList(w, s.set)
	})
	s.mux.HandleFunc("POST "+sets, func(w http.ResponseWriter, r *http.Request) {
		s.creates++
		var body struct {
			RunnerGroupID int
			Name          string
			Labels        []struct{ Name string }
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.RunnerGroupID != 7 ||
			body.Name != "fc-release" || len(body.Labels) != 1 || body.Labels[0].Name != body.Name {
			s.t.Error("incorrect scale set registration")
		}
		s.set = owned
		_, _ = io.WriteString(w, s.set)
	})
	s.mux.HandleFunc("POST "+sets+"/12/sessions", func(w http.ResponseWriter, r *http.Request) {
		s.sessions++
		_, _ = fmt.Fprintf(w, `{
			"sessionId":%q,
			"messageQueueUrl":"https://queue.actions.githubusercontent.com/messages",
			"messageQueueAccessToken":"queue",
			"statistics":{"totalAssignedJobs":1,"totalRunningJobs":1}
		}`, sessionID)
	})
	s.mux.HandleFunc("DELETE "+sets+"/12/sessions/"+sessionID,
		func(w http.ResponseWriter, r *http.Request) {
			s.closes++
			w.WriteHeader(http.StatusNoContent)
		})
}

func writeList(w http.ResponseWriter, item string) {
	if item == "" {
		_, _ = io.WriteString(w, `{"count":0,"value":[]}`)
		return
	}
	_, _ = fmt.Fprintf(w, `{"count":1,"value":[%s]}`, item)
}

func (s *service) queueRoutes() {
	s.mux.HandleFunc("GET /messages", func(w http.ResponseWriter, r *http.Request) {
		s.authorize(r, "Bearer queue")
		if r.Header.Get("X-ScaleSetMaxCapacity") != "4" {
			s.t.Error("did not advertise the pool limit")
		}
		select {
		case poll := <-s.queue:
			if poll.status == 429 {
				w.Header().Set("Retry-After", "9")
			}
			w.WriteHeader(poll.status)
			_, _ = io.WriteString(w, poll.body)
		case <-r.Context().Done():
			return
		}
	})
	s.mux.HandleFunc("POST "+sets+"/12/acquirejobs", func(w http.ResponseWriter, r *http.Request) {
		s.authorize(r, "Bearer queue")
		data, _ := io.ReadAll(r.Body)
		s.acquired = append(s.acquired, string(data))
		writeList(w, "81")
	})
	s.mux.HandleFunc("DELETE /messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.authorize(r, "Bearer queue")
		s.acked = append(s.acked, r.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	})
}

func (s *service) runnerRoutes() {
	s.mux.HandleFunc("POST "+sets+"/12/generatejitconfig",
		func(w http.ResponseWriter, r *http.Request) {
			s.authorize(r, "Bearer "+admin)
			s.jitRequests++
			var body struct{ Name, WorkFolder string }
			if json.NewDecoder(r.Body).Decode(&body) != nil ||
				body.Name != "vm-1" || body.WorkFolder != "_work" {
				s.t.Error("wrong runner reservation")
			}
			if s.jit.status == http.StatusTemporaryRedirect {
				w.Header().Set("Location", "https://other.example/unexpected")
			}
			w.WriteHeader(s.jit.status)
			_, _ = io.WriteString(w, s.jit.body)
		})
	s.mux.HandleFunc("GET "+agents, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("agentName") != "vm-1" {
			s.t.Error("expected a lookup by reservation name")
		}
		writeList(w, s.remote)
	})
	s.mux.HandleFunc("GET "+agents+"/23", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, s.remote)
	})
	s.mux.HandleFunc("DELETE "+agents+"/23", func(w http.ResponseWriter, r *http.Request) {
		s.removals++
		w.WriteHeader(s.deleteStatus)
		if s.deleteStatus == http.StatusConflict {
			_, _ = io.WriteString(w, `{"typeName":"JobStillRunningException"}`)
		}
	})
}
