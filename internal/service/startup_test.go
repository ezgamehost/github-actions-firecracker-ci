package service_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/firecracker"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/service"
)

type unexpectedRequest struct{ t *testing.T }

func (u unexpectedRequest) RoundTrip(*http.Request) (*http.Response, error) {
	u.t.Error("attempted a network request before startup checks finished")
	return nil, errors.New("unexpected network request")
}

func TestServiceStartupFailsBeforeGitHub(t *testing.T) {
	for _, scenario := range []string{
		"missing host", "unreadable secret", "invalid PAT", "invalid state",
		"bad certificate", "port in use", "invalid App", "shared ACME directory",
	} {
		t.Run(scenario, func(t *testing.T) {
			env := newDeployment(t, config.WebhookSource, "pat")
			cfg := env.cfg
			host, err := firecracker.New(cfg.Firecracker, cfg.StateDir)
			if err != nil {
				t.Fatal(err)
			}
			opts := service.Options{
				Host:   host,
				GitHub: &http.Client{Transport: unexpectedRequest{t}},
				Roots:  env.roots,
			}
			opts.Listen = func(context.Context, string, string) (net.Listener, error) {
				if scenario != "port in use" {
					t.Error("unexpected bind attempt")
				}
				return nil, errors.New("port unavailable")
			}
			want := breakStartup(t, &cfg, &opts, scenario)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err = service.Run(ctx, cfg, opts)
			if err == nil || !strings.Contains(err.Error(), want) ||
				strings.Contains(err.Error(), "private-pat") {
				t.Fatalf("startup got %v, want a safe error containing %q", err, want)
			}
		})
	}
}

func breakStartup(t *testing.T, cfg *config.Config, opts *service.Options, scenario string) string {
	t.Helper()
	switch scenario {
	case "missing host":
		opts.Host = nil
		// The missing kernel prevents a launch even on a host with working KVM.
		return ""
	case "invalid state":
		cfg.StateDir = cfg.Firecracker.RootFS
		return "runner state"
	case "shared ACME directory":
		dir := t.TempDir()
		if err := os.Chmod(dir, 0755); err != nil {
			t.Fatal(err)
		}
		cfg.Webhook.TLS = config.TLS{ACME: &config.ACME{Email: "ops@example.com", StateDir: dir}}
		return "private directory"
	case "bad certificate":
		cfg.Webhook.PublicHost = "other.example.net"
		return "certificate"
	case "port in use":
		return "port unavailable"
	case "invalid App":
		cfg.Credentials["ci"] = config.Credential{App: &config.App{
			InstallationID: 45, ClientID: "app", PrivateKeyFile: cfg.Credentials["ci"].PATFile,
		}}
		return "RSA key"
	case "invalid PAT":
		if err := os.WriteFile(
			cfg.Credentials["ci"].PATFile,
			[]byte("private-pat invalid"),
			0600,
		); err != nil {
			t.Fatal(err)
		}
		return "malformed"
	default:
		if err := os.Remove(cfg.Credentials["ci"].PATFile); err != nil {
			t.Fatal(err)
		}
		return "credential"
	}
}
