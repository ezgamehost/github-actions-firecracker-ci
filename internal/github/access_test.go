package github_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/github"
)

func TestRejectInvalidCredentialsBeforeContactingGitHub(t *testing.T) {
	key := secret(t, "invalid private key")
	for _, auth := range []config.Credential{
		{},
		{PATFile: secret(t, " ")},
		{PATFile: secret(t, "one\ntwo")},
		{PATFile: key, App: &config.App{}},
		{App: &config.App{}},
		{App: &config.App{ClientID: "example", InstallationID: 1}},
		{App: &config.App{ClientID: "example", InstallationID: 1, PrivateKeyFile: key}},
	} {
		if _, err := github.NewClient(auth, nil); err == nil {
			t.Error("invalid credential accepted")
		}
	}

	api, err := github.NewClient(pat(t), nil)
	if err != nil || api == nil {
		t.Fatalf("cannot initialize default HTTPS client: %v", err)
	}
}

func TestUnavailableAppCannotFallBackToPAT(t *testing.T) {
	app := newInstallation(t)
	refresh := app.issue(t, repoMetadata, "redacted")
	refresh.status = 403
	api := replay(t, app.auth,
		app.issue(t, repoMetadata, "expired"),
		exchange{route: "GET " + repoPath, status: 401},
		refresh,
	)
	if _, err := api.Resolve(t.Context(), repositoryPool()); err == nil {
		t.Error("accepted revoked installation")
	}
	if err := os.Remove(app.auth.App.PrivateKeyFile); err != nil {
		t.Fatal(err)
	}
	if _, err := api.Resolve(t.Context(), repositoryPool()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected inaccessible signing key, got %v", err)
	}
}

func TestRepositoryOwnershipIsRecheckedBeforeSideEffects(t *testing.T) {
	transferred := get(repoPath, strings.Replace(privateRepo, `"id":9`, `"id":18`, 1))
	public := get(repoPath, strings.Replace(privateRepo, "true", "false", 1))
	redirect := exchange{route: "GET " + repoPath, status: 301}
	redirect.check = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "https://other.invalid/new/repo")
	}
	api := replay(t, pat(t),
		get(repoPath, privateRepo), redirect, public, transferred, transferred, transferred,
	)
	ctx := t.Context()
	pool := repositoryPool()
	if _, err := api.Resolve(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := api.Scan(ctx, repository()); err == nil {
		t.Error("followed redirect")
	}
	if _, err := api.Job(ctx, repository(), 34); err == nil {
		t.Error("accepted a public repository")
	}
	registrar := api.Registrar(pool)
	if _, err := registrar.Register(ctx, "fc-42"); err == nil {
		t.Error("registered after transfer")
	}
	if _, err := registrar.Find(ctx, "fc-42"); err == nil {
		t.Error("looked up a transferred runner")
	}
	if err := registrar.Remove(ctx, 85); err == nil {
		t.Error("deleted after transfer")
	}
}

func TestOrganizationDiscoveryRequiresAllPrivateRepositories(t *testing.T) {
	org := get(orgPath, orgBody)
	for _, list := range []string{
		"[]",
		"[" + strings.Replace(privateRepo, "acme/build", "other/build", 1) + "]",
		"[" + strings.Replace(privateRepo, "true", "false", 1) + "]",
		"[" + strings.Replace(privateRepo, "true", `true,"visibility":"internal"`, 1) + "]",
	} {
		api := replay(t, pat(t), org, get(orgPath+"/repos", list))
		if _, err := api.Resolve(t.Context(), organizationPool()); err == nil {
			t.Errorf("invalid organization allowlist result accepted: %s", list)
		}
	}
	pool := organizationPool()
	pool.Source, pool.RepositoryIDs = config.ScaleSetSource, nil
	changed := get(orgPath, `{"id":98,"login":"acme"}`)
	denied := exchange{route: "GET " + orgPath, status: 404}
	remove := exchange{route: "DELETE " + orgPath + runnersPath + "/85", status: 404}
	api := replay(t, pat(t), org, changed, org, remove, denied)
	if items, err := api.Resolve(t.Context(), pool); err != nil || len(items) != 0 {
		t.Errorf("scale set should verify only its organization: %v", err)
	}
	if _, err := api.Resolve(t.Context(), pool); err == nil {
		t.Error("accepted reassigned organization name")
	}
	if err := api.Registrar(organizationPool()).Remove(t.Context(), 85); err == nil {
		t.Error("confirmed deletion after losing access")
	}
}

func TestRateLimitsApplyAcrossTheCredential(t *testing.T) {
	reset := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
	for _, test := range []struct {
		status int
		body   string
		header map[string]string
	}{
		{429, "", nil},
		{403, `{"message":"secondary rate limit exceeded"}`, nil},
		{403, "", map[string]string{"Retry-After": "30"}},
		{403, "", map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}},
	} {
		limited := exchange{route: "GET " + repoPath, status: test.status, body: test.body}
		limited.check = func(w http.ResponseWriter, _ *http.Request) {
			for key, value := range test.header {
				w.Header().Set(key, value)
			}
		}
		api := replay(t, pat(t), limited)
		if _, err := api.Resolve(t.Context(), repositoryPool()); err == nil {
			t.Error("failed to report GitHub limit")
		}
		_, err := api.Resolve(t.Context(), organizationPool())
		if err == nil || !strings.Contains(err.Error(), "rate limited") {
			t.Errorf("expected local backoff, got %v", err)
		}
	}
}

func TestCredentialQueueHonorsShutdown(t *testing.T) {
	requested := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	held := get(repoPath, privateRepo)
	held.check = func(http.ResponseWriter, *http.Request) {
		close(requested)
		<-release
	}
	api := replay(t, pat(t), held)
	active, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := api.Resolve(active, repositoryPool())
		done <- err
	}()
	select {
	case <-requested:
	case err := <-done:
		t.Fatalf("request failed before reaching the server: %v", err)
	}

	waiting, stop := context.WithCancel(t.Context())
	stop()
	if _, err := api.Resolve(waiting, organizationPool()); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled queued request: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("canceled active request: %v", err)
	}
}

func TestFailedRotationRejectsWorkUntilPATRepaired(t *testing.T) {
	auth := pat(t)
	api := replay(t, auth, get(repoPath, privateRepo))
	if err := os.Truncate(auth.PATFile, (1<<20)+1); err != nil {
		t.Fatal(err)
	}
	if _, err := api.Resolve(t.Context(), repositoryPool()); err == nil {
		t.Fatal("oversized replacement credential used")
	}
	if err := os.WriteFile(auth.PATFile, []byte("restored"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := api.Resolve(t.Context(), repositoryPool()); err != nil {
		t.Fatal(err)
	}
}
