// Package github implements GitHub.com REST discovery and runner registration.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

// Client is shared by all pools using one GitHub credential. Serialize requests
// per credential so concurrent scans share token refreshes and rate limits.
type Client struct {
	credential config.Credential
	http       http.Client
	gate       chan struct{}
	tokens     map[grant]installationToken
	pages      map[string]page
	cacheBytes int
	resumeAt   time.Time
}

func NewClient(credential config.Credential, client *http.Client) (*Client, error) {
	if err := validateCredential(credential); err != nil {
		return nil, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	transport := *client
	if transport.Timeout <= 0 {
		transport.Timeout = 30 * time.Second
	}
	// A redirect may indicate a transfer. Never follow it with credentials.
	transport.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{
		credential: credential,
		http:       transport,
		gate:       make(chan struct{}, 1),
		tokens:     make(map[grant]installationToken),
		pages:      make(map[string]page),
	}, nil
}

type request struct {
	method string
	path   string
	access grant
	body   any
	cache  bool
}

type page struct {
	body []byte
	etag string
	next bool
}

type statusError struct {
	method string
	status int
}

func (e statusError) Error() string {
	return fmt.Sprintf("HTTP %d %s", e.status, http.StatusText(e.status))
}

func (c *Client) do(ctx context.Context, req request, result any) (bool, error) {
	select {
	case c.gate <- struct{}{}:
		defer func() { <-c.gate }()
	case <-ctx.Done():
		return false, ctx.Err()
	}

	data, err := c.authorized(ctx, req)
	if err != nil {
		return false, fmt.Errorf("GitHub %s %s: %w", req.method, req.path, err)
	}
	if result != nil {
		if err := json.Unmarshal(data.body, result); err != nil {
			return false, fmt.Errorf("invalid GitHub response for %s", req.path)
		}
	}
	if req.cache {
		c.remember(req.path, data)
	}
	return data.next, nil
}

func (c *Client) authorized(ctx context.Context, req request) (page, error) {
	for attempt := 0; ; attempt++ {
		token, err := c.token(ctx, req.access)
		if err != nil {
			return page{}, err
		}
		data, err := c.send(ctx, req, token)
		if c.credential.App == nil ||
			!errors.Is(err, statusError{req.method, http.StatusUnauthorized}) {
			return data, err
		}
		delete(c.tokens, req.access)
		// Retry a read once. Lost JIT creation responses require reconciliation.
		if req.method != http.MethodGet || attempt > 0 {
			return page{}, err
		}
	}
}

func (c *Client) send(ctx context.Context, req request, token string) (page, error) {
	if time.Now().Before(c.resumeAt) {
		return page{}, fmt.Errorf("GitHub rate limited until %s", c.resumeAt.UTC())
	}
	message, err := req.build(ctx, token)
	if err != nil {
		return page{}, err
	}
	cached, present := c.pages[req.path]
	if req.cache && present {
		message.Header.Set("If-None-Match", cached.etag)
	}
	response, err := c.http.Do(message)
	if err != nil {
		// Never include transport errors that may quote private headers.
		if ctx.Err() != nil {
			return page{}, ctx.Err()
		}
		return page{}, errors.New("request failed before a response was available")
	}
	defer func() { _ = response.Body.Close() }()

	c.observeLimits(response)
	if req.cache && present && response.StatusCode == http.StatusNotModified {
		return cached, nil
	}
	return readResponse(req.method, response)
}

func (req request) build(ctx context.Context, token string) (*http.Request, error) {
	var body io.Reader
	if req.body != nil {
		data, err := json.Marshal(req.body)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}

	message, err := http.NewRequestWithContext(
		ctx,
		req.method,
		"https://api.github.com"+req.path,
		body,
	)
	if err != nil {
		return nil, err
	}
	message.Header.Set("Authorization", "Bearer "+token)
	message.Header.Set("Accept", "application/vnd.github+json")
	message.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	message.Header.Set("User-Agent", "firecracker-ci")
	if body != nil {
		message.Header.Set("Content-Type", "application/json")
	}
	return message, nil
}

func readResponse(method string, response *http.Response) (page, error) {
	expected := http.StatusOK
	switch method {
	case http.MethodPost:
		expected = http.StatusCreated
	case http.MethodDelete:
		expected = http.StatusNoContent
	}
	if response.StatusCode != expected {
		// GitHub can echo request data in errors. Log status only.
		return page{}, statusError{method, response.StatusCode}
	}

	const limit = 32 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return page{}, errors.New("incomplete GitHub response")
	}
	if len(body) > limit {
		return page{}, errors.New("GitHub response exceeds 32 MiB")
	}
	return page{
		body: body,
		etag: response.Header.Get("ETag"),
		next: strings.Contains(response.Header.Get("Link"), `rel="next"`),
	}, nil
}

func (c *Client) remember(path string, data page) {
	const maxBytes = 16 << 20
	c.cacheBytes -= len(c.pages[path].body)
	delete(c.pages, path)
	if data.etag == "" || len(data.body) > maxBytes {
		return
	}
	if c.cacheBytes+len(data.body) > maxBytes {
		clear(c.pages)
		c.cacheBytes = 0
	}
	c.cacheBytes += len(data.body)
	c.pages[path] = data
}

func (c *Client) observeLimits(response *http.Response) {
	header := response.Header
	if seconds, err := strconv.Atoi(header.Get("Retry-After")); err == nil && seconds > 0 {
		c.resumeAt = time.Now().Add(time.Duration(seconds) * time.Second)
		return
	}
	if header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			c.resumeAt = time.Unix(reset, 0)
			return
		}
	}
	switch response.StatusCode {
	case http.StatusForbidden:
		data, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		if !bytes.Contains(data, []byte("secondary rate limit")) {
			return
		}
		fallthrough
	case http.StatusTooManyRequests:
		c.resumeAt = time.Now().Add(time.Minute)
	}
}

// Build subsequent URLs locally. GitHub's Link header indicates whether
// another page exists, but it never controls the host or path of a request.
func pages[T any](ctx context.Context, client *Client, req request, visit func(T) error) error {
	separator := "?"
	if strings.Contains(req.path, "?") {
		separator = "&"
	}
	prefix := req.path + separator + "per_page=100&page="
	for number := 1; ; number++ {
		var chunk T
		req.path = prefix + strconv.Itoa(number)
		more, err := client.do(ctx, req, &chunk)
		if err != nil {
			return err
		}
		if err := visit(chunk); err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
}
