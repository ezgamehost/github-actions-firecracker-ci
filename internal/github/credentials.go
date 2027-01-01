package github

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

// Each installation token grants only the permissions used by that endpoint.
type grant struct {
	repositoryID int64
	permission   string
	write        bool
}

type installationToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func validateCredential(credential config.Credential) error {
	if credential.App == nil {
		_, err := readPAT(credential.PATFile)
		return err
	}
	if credential.PATFile != "" {
		return errors.New("select exactly one GitHub credential")
	}
	app := credential.App
	if app.ClientID == "" || app.InstallationID < 1 {
		return errors.New("missing GitHub App client or installation ID")
	}
	_, err := readKey(app.PrivateKeyFile)
	return err
}

func readPAT(path string) (string, error) {
	data, err := config.ReadSecret(path)
	if err != nil {
		return "", fmt.Errorf("read GitHub PAT: %w", err)
	}
	value := strings.TrimSpace(string(data))
	if value == "" || strings.ContainsAny(value, " \t\r\n") {
		return "", errors.New("empty or malformed GitHub PAT")
	}
	return value, nil
}

func readKey(path string) (*rsa.PrivateKey, error) {
	pem, err := config.ReadSecret(path)
	if err != nil {
		return nil, fmt.Errorf("read GitHub App key: %w", err)
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM(pem)
	if err != nil {
		return nil, errors.New("invalid GitHub App RSA key")
	}
	return key, nil
}

func (c *Client) token(ctx context.Context, access grant) (string, error) {
	if c.credential.App == nil {
		return readPAT(c.credential.PATFile)
	}
	if token := c.tokens[access]; time.Until(token.ExpiresAt) > time.Minute {
		return token.Token, nil
	}

	token, err := c.exchange(ctx, access)
	if err != nil {
		return "", fmt.Errorf("create GitHub installation token: %w", err)
	}
	c.tokens[access] = token
	return token.Token, nil
}

func (c *Client) exchange(ctx context.Context, access grant) (installationToken, error) {
	app := c.credential.App
	key, err := readKey(app.PrivateKeyFile)
	if err != nil {
		return installationToken{}, err
	}
	now := time.Now()
	claims := jwt.RegisteredClaims{
		Issuer:    app.ClientID,
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
	if err != nil {
		return installationToken{}, err
	}

	data, err := c.send(ctx, request{
		method: http.MethodPost,
		path:   fmt.Sprintf("/app/installations/%d/access_tokens", app.InstallationID),
		body:   access.payload(),
	}, signed)
	if err != nil {
		return installationToken{}, err
	}
	var token installationToken
	if json.Unmarshal(data.body, &token) != nil || token.Token == "" ||
		!token.ExpiresAt.After(now) {
		return installationToken{}, errors.New("invalid or expired installation token")
	}
	return token, nil
}

func (g grant) payload() any {
	permissions := map[string]string{"metadata": "read"}
	if g.permission != "" {
		permissions[g.permission] = "read"
		if g.write {
			permissions[g.permission] = "write"
		}
	}
	body := map[string]any{"permissions": permissions}
	if g.repositoryID != 0 {
		body["repository_ids"] = []int64{g.repositoryID}
	}
	return body
}
