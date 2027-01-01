package github_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

const (
	metadataOnly = `{"permissions":{"metadata":"read"}}`
	repoMetadata = `{"repository_ids":[104],"permissions":{"metadata":"read"}}`
	readActions  = `{"repository_ids":[104],"permissions":{"metadata":"read","actions":"read"}}`
	adminRepo    = `{"repository_ids":[104],
		"permissions":{"metadata":"read","administration":"write"}}`
	manageOrg = `{"permissions":{"metadata":"read","organization_self_hosted_runners":"write"}}`
	readOrg   = `{"permissions":{"metadata":"read","organization_self_hosted_runners":"read"}}`
)

type installation struct {
	auth config.Credential
	key  *rsa.PublicKey
}

func newInstallation(t *testing.T) installation {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	block := pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	app := config.App{
		ClientID:       "Iv1.example",
		InstallationID: 67,
		PrivateKeyFile: secret(t, string(pem.EncodeToMemory(&block))),
	}
	return installation{auth: config.Credential{App: &app}, key: &key.PublicKey}
}

func (app installation) issue(t *testing.T, scope, token string) exchange {
	t.Helper()
	expiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	return exchange{
		route:  "POST /app/installations/67/access_tokens",
		status: 201,
		body:   fmt.Sprintf(`{"token":%q,"expires_at":%q}`, token, expiry),
		check: func(_ http.ResponseWriter, req *http.Request) {
			expectBody(t, req, scope)
			encoded := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
			var claims jwt.RegisteredClaims
			_, err := jwt.ParseWithClaims(encoded, &claims, func(*jwt.Token) (any, error) {
				return app.key, nil
			}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer("Iv1.example"))
			if err != nil || claims.IssuedAt == nil || claims.ExpiresAt == nil ||
				claims.IssuedAt.After(
					time.Now(),
				) || time.Until(claims.ExpiresAt.Time) > 10*time.Minute {
				t.Error("invalid GitHub App authentication")
			}
		},
	}
}

func authenticated(t *testing.T, step exchange, token string) exchange {
	t.Helper()
	step.check = func(_ http.ResponseWriter, req *http.Request) {
		expectToken(t, req, token)
	}
	return step
}

func TestOrganizationAppDiscoversOnlyAllowedRepositories(t *testing.T) {
	app := newInstallation(t)
	org := authenticated(t, get(orgPath, orgBody), "metadata")
	first := get(orgPath+"/repos", `[{"id":44}]`)
	first.check = func(w http.ResponseWriter, r *http.Request) {
		expectToken(t, r, "metadata")
		if r.URL.Query().Get("type") != "private" {
			t.Error("discovery must select private repositories")
		}
		w.Header().Set("Link", `<https://api.github.com/next>; rel="next"`)
	}
	path := orgPath + runnersPath
	remove := exchange{route: "DELETE " + path + "/85", status: 204}
	api := replay(t, app.auth,
		app.issue(t, metadataOnly, "metadata"), org, first,
		get(orgPath+"/repos", "["+privateRepo+"]"),
		app.issue(t, repoMetadata, "repo"), authenticated(t, get(repoPath, privateRepo), "repo"),
		app.issue(t, readActions, "jobs"), authenticated(t, get(jobPath, queued), "jobs"),
		org, app.issue(t, manageOrg, "write"), registration(t, orgPath, "write"),
		org, app.issue(t, readOrg, "read"), authenticated(t, get(path, listBody), "read"),
		org, authenticated(t, remove, "write"),
	)

	ctx := t.Context()
	pool := organizationPool()
	sources, err := api.Resolve(ctx, pool)
	if err != nil || len(sources) != 1 || sources[0] != repository() {
		t.Fatalf("resolve: %v %v", sources, err)
	}
	if _, err := api.Job(ctx, sources[0], 34); err != nil {
		t.Fatal(err)
	}
	registrar := api.Registrar(pool)
	jit, err := registrar.Register(ctx, "fc-42")
	if err != nil {
		t.Fatal(err)
	}
	remote, err := registrar.Find(ctx, "fc-42")
	if err != nil || remote.ID != jit.ID {
		t.Fatalf("runner lookup failed: %v", err)
	}
	if err := registrar.Remove(ctx, remote.ID); err != nil {
		t.Fatal(err)
	}
}

func TestRevokedInstallationRefreshesReadsWithoutReplayingWrites(t *testing.T) {
	app := newInstallation(t)
	revoked := exchange{route: "GET " + repoPath, status: 401}
	repo := authenticated(t, get(repoPath, privateRepo), "fresh")
	post := registration(t, repoPath, "denied")
	post.status = 401
	api := replay(t, app.auth,
		app.issue(t, repoMetadata, "expired"), authenticated(t, revoked, "expired"),
		app.issue(t, repoMetadata, "fresh"), repo,
		app.issue(t, adminRepo, "denied"), post,
		repo, app.issue(t, adminRepo, "renewed"), registration(t, repoPath, "renewed"),
	)

	registrar := api.Registrar(repositoryPool())
	if _, err := registrar.Register(t.Context(), "fc-42"); err == nil {
		t.Error("denied registration accepted")
	}
	if _, err := registrar.Register(t.Context(), "fc-42"); err != nil {
		t.Fatal(err)
	}
}

func TestNoFallbackOnInvalidInstallationToken(t *testing.T) {
	app := newInstallation(t)
	for _, body := range []string{
		"sensitive",
		`{"token":"sensitive","expires_at":"2000-01-01T00:00:00Z"}`,
	} {
		issue := app.issue(t, repoMetadata, "ignored")
		issue.body = body
		api := replay(t, app.auth, issue)
		_, err := api.Resolve(t.Context(), repositoryPool())
		if err == nil || strings.Contains(err.Error(), "sensitive") {
			t.Error("invalid installation token accepted or disclosed")
		}
	}
}
