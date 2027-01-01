package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

const maxPayload = 25 << 20

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	name, routed := strings.CutPrefix(r.URL.EscapedPath(), pathPrefix)
	hook, known := s.hooks[name]
	if !routed || !known {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.certs.valid() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}

	// Bound buffering across concurrent requests, including unsigned requests.
	select {
	case s.pending <- struct{}{}:
		defer func() { <-s.pending }()
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// Leave time for headers and the response within GitHub's ten-second deadline.
	ctx, cancel := context.WithTimeout(r.Context(), 7*time.Second)
	defer cancel()
	r.Body = http.MaxBytesReader(w, r.Body, maxPayload)
	body, status := authenticatedBody(r, hook.SecretFile)
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	w.WriteHeader(s.deliver(ctx, name, r.Header, body))
}

func secret(path string) ([]byte, error) {
	contents, err := config.ReadSecret(path)
	if err != nil {
		return nil, err
	}
	value := bytes.TrimRight(contents, "\r\n")
	if len(bytes.TrimSpace(value)) == 0 {
		return nil, errors.New("secret file is empty")
	}
	return value, nil
}

func authenticatedBody(r *http.Request, path string) ([]byte, int) {
	signatures := r.Header.Values("X-Hub-Signature-256")
	if len(signatures) != 1 {
		return nil, http.StatusUnauthorized
	}
	digest, ok := strings.CutPrefix(signatures[0], "sha256=")
	if !ok || len(digest) != 2*sha256.Size {
		return nil, http.StatusUnauthorized
	}
	signature, err := hex.DecodeString(digest)
	if err != nil {
		return nil, http.StatusUnauthorized
	}
	key, err := secret(path)
	if err != nil {
		return nil, http.StatusServiceUnavailable
	}

	if r.ContentLength > maxPayload {
		return nil, http.StatusRequestEntityTooLarge
	}
	mac := hmac.New(sha256.New, key)
	body, err := io.ReadAll(io.TeeReader(r.Body, mac))
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return nil, http.StatusRequestEntityTooLarge
	}
	if err != nil {
		return nil, http.StatusBadRequest
	}
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return nil, http.StatusUnauthorized
	}
	return body, 0
}

func (s *Server) deliver(ctx context.Context, hook string, headers http.Header, body []byte) int {
	event := headers.Get("X-GitHub-Event")
	deliveryID := headers.Get("X-GitHub-Delivery")
	if event == "" || deliveryID == "" || len(deliveryID) > 128 {
		return http.StatusBadRequest
	}
	if event != "workflow_job" {
		if !json.Valid(body) {
			return http.StatusBadRequest
		}
		return http.StatusNoContent
	}

	var payload workflowEvent
	if err := json.Unmarshal(body, &payload); err != nil {
		return http.StatusBadRequest
	}
	switch payload.Action {
	case "queued", "waiting", "in_progress", "completed":
	default:
		if payload.Action == "" {
			return http.StatusBadRequest
		}
		return http.StatusNoContent
	}
	if !payload.valid() {
		return http.StatusBadRequest
	}
	delivery := payload.delivery(hook, deliveryID)
	if err := s.receive(ctx, delivery); err != nil {
		s.logger.Error("webhook could not be persisted", "hook", hook, "delivery", deliveryID)
		return http.StatusServiceUnavailable
	}
	return http.StatusAccepted
}

type identity struct {
	ID int64 `json:"id"`
}

type workflowEvent struct {
	Action       string   `json:"action"`
	Installation identity `json:"installation"`
	Repository   struct {
		ID    int64    `json:"id"`
		Owner identity `json:"owner"`
	} `json:"repository"`
	Job struct {
		ID         int64    `json:"id"`
		RunID      int64    `json:"run_id"`
		RunAttempt int64    `json:"run_attempt"`
		RunnerID   int64    `json:"runner_id"`
		Status     string   `json:"status"`
		Labels     []string `json:"labels"`
	} `json:"workflow_job"`
}

func (e workflowEvent) valid() bool {
	return e.Repository.ID > 0 && e.Repository.Owner.ID > 0 &&
		e.Installation.ID >= 0 && e.Job.ID > 0 && e.Job.RunID > 0 &&
		e.Job.RunAttempt >= 0 && e.Job.RunnerID >= 0 &&
		(e.Job.Status == "" || e.Job.Status == e.Action)
}

func (e workflowEvent) delivery(hook, id string) runner.Delivery {
	return runner.Delivery{
		Hook:           hook,
		ID:             id,
		OwnerID:        e.Repository.Owner.ID,
		InstallationID: e.Installation.ID,
		Job: runner.Job{
			RepositoryID: e.Repository.ID,
			ID:           e.Job.ID,
			RunID:        e.Job.RunID,
			RunAttempt:   max(1, e.Job.RunAttempt),
			RunnerID:     e.Job.RunnerID,
			Status:       e.Action,
			Labels:       e.Job.Labels,
		},
	}
}
