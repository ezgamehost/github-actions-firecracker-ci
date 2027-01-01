package webhook_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

const queuedJob = `{
  "action": "queued",
  "installation": {"id": 321},
  "repository": {"id": 22, "owner": {"id": 17}},
  "workflow_job": {
    "id": 42001, "run_id": 810, "run_attempt": 2, "status": "queued",
    "name": "test 日本語", "labels": ["linux", "fc-build"], "runner_id": null
  }
}`

func sign(request *http.Request, key, body string) {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = io.WriteString(mac, body)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	request.Header.Set("X-Hub-Signature-256", signature)
}

func (e *endpoint) request(t *testing.T, event, body string) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(
		t.Context(), http.MethodPost, e.url, strings.NewReader(body),
	)
	requireSuccess(t, err)
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	request.Header.Set("X-GitHub-Event", event)
	request.Header.Set("X-GitHub-Delivery", "7b345f75-83b3-444a-9751-269c927a5c87")
	sign(request, hookSecret, body)
	return request
}

func (e *endpoint) send(t *testing.T, request *http.Request, want int) *x509.Certificate {
	t.Helper()
	response, err := e.client.Do(request)
	requireSuccess(t, err)
	requireSuccess(t, response.Body.Close())
	if response.StatusCode != want {
		t.Fatalf("got HTTP %d, want %d", response.StatusCode, want)
	}
	return response.TLS.PeerCertificates[0]
}

func TestSignedWorkflowDelivery(t *testing.T) {
	issuer := testAuthority(t)
	cfg := issuer.files(t, "ci.example.com")
	site := serveFiles(t, cfg, issuer)
	for _, status := range []string{"queued", "waiting", "in_progress", "completed"} {
		t.Run(status, func(t *testing.T) {
			body := strings.ReplaceAll(queuedJob, "queued", status)
			expected := runner.Delivery{
				Hook: "ci", InstallationID: 321, OwnerID: 17,
				ID: "7b345f75-83b3-444a-9751-269c927a5c87",
				Job: runner.Job{
					RepositoryID: 22, ID: 42001, RunID: 810, RunAttempt: 2,
					Status: status, Labels: []string{"linux", "fc-build"},
				},
			}
			if status == "in_progress" || status == "completed" {
				body = strings.Replace(body, "null", "550", 1)
				expected.Job.RunnerID = 550
			}
			request := site.request(t, "workflow_job", body)
			site.send(t, request, http.StatusAccepted)
			select {
			case delivery := <-site.delivered:
				if !reflect.DeepEqual(delivery, expected) {
					t.Errorf("received %+v, want %+v", delivery, expected)
				}
			default:
				t.Fatal("delivery acknowledged before reaching storage")
			}
		})
	}
}

func TestWebhookRejectsInvalidDelivery(t *testing.T) {
	issuer := testAuthority(t)
	cfg := issuer.files(t, "ci.example.com")
	site := serveFiles(t, cfg, issuer)
	for _, test := range []struct {
		name string
		body string
		want int
	}{
		{"bad JSON", "{", 400},
		{"missing action", "{}", 400},
		{"missing job", `{"action":"queued"}`, 400},
		{"irrelevant action", `{"action":"other"}`, 204},
		{"conflicting status", strings.Replace(queuedJob, "queued", "completed", 1), 400},
		{"no repository", strings.Replace(queuedJob, "22", "0", 1), 400},
		{"no run", strings.Replace(queuedJob, "810", "0", 1), 400},
	} {
		t.Run(test.name, func(t *testing.T) {
			site.send(t, site.request(t, "workflow_job", test.body), test.want)
		})
	}
	site.send(t, site.request(t, "ping", "{"), 400)
	site.send(t, site.request(t, "push", "{}"), 204)
	for _, header := range []string{"X-GitHub-Event", "X-GitHub-Delivery", "Content-Type"} {
		request := site.request(t, "workflow_job", queuedJob)
		request.Header.Del(header)
		want := http.StatusBadRequest
		if header == "Content-Type" {
			want = http.StatusUnsupportedMediaType
		}
		site.send(t, request, want)
	}
	request := site.request(t, "workflow_job", queuedJob)
	request.Header.Set("X-GitHub-Delivery", "storage-unavailable")
	site.send(t, request, 503)
	if len(site.delivered) != 0 {
		t.Fatal("invalid or unrelated deliveries reached the queue")
	}
}

func TestSignatureAndSecretRotation(t *testing.T) {
	issuer := testAuthority(t)
	cfg := issuer.files(t, "ci.example.com")
	site := serveFiles(t, cfg, issuer)
	for _, signature := range []string{"", "sha1=abc", "sha256=" + strings.Repeat("z", 64)} {
		request := site.request(t, "workflow_job", queuedJob)
		request.Header.Del("X-Hub-Signature-256")
		if signature != "" {
			request.Header.Set("X-Hub-Signature-256", signature)
		}
		site.send(t, request, 401)
	}
	tampered := site.request(t, "workflow_job", queuedJob)
	sign(tampered, hookSecret, queuedJob+"\n")
	site.send(t, tampered, 401)
	secretPath := cfg.Hooks["ci"].SecretFile
	requireSuccess(t, os.Remove(secretPath))
	site.send(t, site.request(t, "workflow_job", queuedJob), 503)
	oversized := bytes.Repeat([]byte("x"), (1<<20)+1)
	requireSuccess(t, os.WriteFile(secretPath, oversized, 0600))
	site.send(t, site.request(t, "workflow_job", queuedJob), 503)
	requireSuccess(t, os.WriteFile(secretPath, []byte("new-rotated-secret"), 0600))
	site.send(t, site.request(t, "workflow_job", queuedJob), 401)
	if len(site.delivered) != 0 {
		t.Fatal("an unauthenticated delivery reached the queue")
	}

	// A repository webhook linked to a PAT has no App installation.
	body := strings.Replace(queuedJob, `"installation": {"id": 321},`, "", 1)
	body = strings.Replace(body, `"run_attempt": 2,`, "", 1)
	rotated := site.request(t, "workflow_job", body)
	sign(rotated, "new-rotated-secret", body)
	site.send(t, rotated, 202)
	select {
	case delivery := <-site.delivered:
		if delivery.InstallationID != 0 || delivery.Job.RunAttempt != 1 {
			t.Fatal("unexpected PAT webhook metadata")
		}
	default:
		t.Fatal("rotated webhook delivery never arrived")
	}
}

func TestWebhookRouteAndSizeLimits(t *testing.T) {
	issuer := testAuthority(t)
	site := serveFiles(t, issuer.files(t, "hooks.example.com"), issuer)
	wrong := site.request(t, "workflow_job", queuedJob)
	wrong.URL.Path = "/webhooks/github/not-configured"
	site.send(t, wrong, 404)
	read := site.request(t, "workflow_job", queuedJob)
	read.Method = http.MethodGet
	site.send(t, read, 405)
	oversized := site.request(t, "workflow_job", queuedJob)
	oversized.Header.Set("Expect", "100-continue")
	oversized.ContentLength = (25 << 20) + 1
	oversized.Body = io.NopCloser(io.LimitReader(rand.Reader, oversized.ContentLength))
	site.send(t, oversized, 413)
}
