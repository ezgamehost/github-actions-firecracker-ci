package config_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

func TestExampleConfiguration(t *testing.T) {
	cfg, err := config.Load("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != 1 || cfg.StateDir != "/var/lib/firecracker-ci" || cfg.HostMaxRunners != 12 {
		t.Fatal("example host settings were not loaded")
	}
	vm := cfg.Firecracker
	if vm.Binary == "" || vm.Kernel == "" || vm.RootFS == "" || vm.BootArgs == "" ||
		vm.VCPUs != 2 || vm.MemoryMiB != 4096 || len(vm.Taps) != cfg.HostMaxRunners ||
		vm.Taps[0] != "tap0" || vm.Taps[11] != "tap11" {
		t.Fatalf("unexpected guest settings: %+v", vm)
	}
	if len(cfg.Pools) != 3 || cfg.Pools[0].Source != config.WebhookSource ||
		cfg.Pools[1].PollInterval != time.Minute || cfg.Pools[2].Source != config.ScaleSetSource {
		t.Fatalf("unexpected example pools: %+v", cfg.Pools)
	}
	if cfg.Webhook == nil || cfg.Webhook.PublicHost != "hooks.example.com" ||
		cfg.Webhook.Hooks["ci"].SecretFile == "" || cfg.Webhook.TLS.CertFile == "" ||
		cfg.Webhook.TLS.KeyFile == "" || cfg.Webhook.TLS.ACME != nil {
		t.Fatal("expected a webhook with file-based TLS")
	}
}

const host = `version: 1
state_dir: /host/state
host_max_runners: 2
firecracker:
  binary: /host/bin/firecracker
  kernel: /host/vmlinux
  rootfs: /host/rootfs.ext4
  boot_args: console=ttyS0 reboot=k panic=1
  vcpus: 2
  memory_mib: 2048
  taps: [fc0, fc1]
credentials:
  builds:
    app: {client_id: Iv1.example, installation_id: 456, private_key_file: /host/key}
  tests:
    pat_file: /host/pat
`

const endpoint = `webhook:
  public_host: hooks.example.com
  listen: "[::]:8443"
  tls:
    acme: {email: ops@example.com, state_dir: /host/acme}
  hooks:
    ci: {secret_file: /host/signing}
`

const repository = "    repository: {name: acme/api, id: 9007199254740993, owner_id: 12}\n"

const organization = "    organization: {name: acme, id: 12}\n"

func document(source, credential, scope string) string {
	data := host
	if source == "webhook" {
		data += endpoint
	}
	data += fmt.Sprintf(`pools:
  - name: fc-build
    source: %s
    credential: %s
    runner_group_id: 3
    max_runners: 1
`, source, credential)
	if scope == "repository" {
		data += repository
	} else {
		data += organization
		if source != "scale_set" {
			data += "    repository_ids: [101, 102]\n"
		}
	}
	switch source {
	case "webhook":
		data += "    hook: ci\n"
	case "poll":
		data += "    poll_interval: 2m\n"
	}
	if source != "scale_set" {
		data += "    labels: [linux, FC-BUILD]\n"
	}
	return data
}

func writeFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func load(t *testing.T, data string) config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	writeFile(t, path, data)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSupportedPools(t *testing.T) {
	for _, source := range []string{"webhook", "poll", "scale_set"} {
		for _, credential := range []string{"builds", "tests"} {
			for _, scope := range []string{"repository", "organization"} {
				t.Run(source+"/"+credential+"/"+scope, func(t *testing.T) {
					cfg := load(t, document(source, credential, scope))
					if len(cfg.Pools) != 1 || cfg.Pools[0].Source != source ||
						cfg.Pools[0].Credential != credential {
						t.Fatalf("unexpected pools: %+v", cfg.Pools)
					}
					checkCredential(t, cfg.Credentials[credential], credential)
					checkSource(t, cfg, source)
					checkScope(t, cfg.Pools[0], scope)
				})
			}
		}
	}
}

func checkCredential(t *testing.T, credential config.Credential, name string) {
	t.Helper()
	if name == "tests" {
		if credential.App != nil || credential.PATFile != "/host/pat" {
			t.Error("expected a PAT file")
		}
		return
	}
	app := credential.App
	if credential.PATFile != "" || app == nil || app.ClientID != "Iv1.example" ||
		app.InstallationID != 456 || app.PrivateKeyFile != "/host/key" {
		t.Error("expected a GitHub App installation and key file")
	}
}

func checkSource(t *testing.T, cfg config.Config, source string) {
	t.Helper()
	pool := cfg.Pools[0]
	if source == "webhook" {
		if cfg.Webhook == nil || pool.Hook != "ci" ||
			cfg.Webhook.Hooks[pool.Hook].SecretFile != "/host/signing" ||
			cfg.Webhook.TLS.ACME == nil || cfg.Webhook.TLS.ACME.Email != "ops@example.com" {
			t.Fatal("expected a webhook with automatic TLS")
		}
	} else if cfg.Webhook != nil || pool.Hook != "" {
		t.Fatal("unexpected webhook on an outbound-only host")
	}
	if source == "poll" && pool.PollInterval != 2*time.Minute {
		t.Errorf("poll interval = %s, want 2m", pool.PollInterval)
	}
	if source == "scale_set" {
		if len(pool.Labels) != 0 {
			t.Error("scale set should advertise only its name")
		}
	} else if !slices.Equal(pool.Labels, []string{"linux", "FC-BUILD"}) {
		t.Errorf("unexpected runner labels: %q", pool.Labels)
	}
}

func checkScope(t *testing.T, pool config.Pool, scope string) {
	t.Helper()
	if scope == "repository" {
		repo := pool.Repository
		if pool.Organization != nil || repo == nil || repo.Name != "acme/api" ||
			repo.ID != 9007199254740993 || repo.OwnerID != 12 || len(pool.RepositoryIDs) != 0 {
			t.Error("expected exact repository and owner identity")
		}
		return
	}
	org := pool.Organization
	if pool.Repository != nil || org == nil || org.Name != "acme" || org.ID != 12 {
		t.Error("expected exact organization identity")
	}
	if pool.Source != "scale_set" && !slices.Equal(pool.RepositoryIDs, []int64{101, 102}) {
		t.Errorf("unexpected repository allowlist: %v", pool.RepositoryIDs)
	}
}

func TestOfflineLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if _, err := config.Load(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing configuration: got %v", err)
	}
	data := strings.ReplaceAll(document("webhook", "builds", "repository"), "/host", dir)
	writeFile(t, path, data)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.CheckSecrets(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup should require credentials, got %v", err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("offline validation changed the host directory: %v, %v", files, err)
	}
}

func TestDiagnosticsIdentifyFieldsWithoutValues(t *testing.T) {
	base := document("webhook", "tests", "repository")
	for original, field := range map[string]string{
		"/host/pat":         "credentials.tests.pat_file",
		"/host/signing":     "webhook.hooks.ci.secret_file",
		"ops@example.com":   "webhook.tls.acme.email",
		"hooks.example.com": "webhook.public_host",
	} {
		t.Run(field, func(t *testing.T) {
			message := reject(t, strings.Replace(base, original, "sensitive-value", 1))
			if !strings.Contains(message, field) {
				t.Fatalf("expected error to identify %s, got %q", field, message)
			}
		})
	}
}

func reject(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	writeFile(t, path, data)
	cfg, err := config.Load(path)
	if err == nil {
		t.Fatal("invalid configuration accepted")
	}
	if strings.Contains(err.Error(), "sensitive-value") {
		t.Fatal("error disclosed a secret value")
	}
	if !reflect.ValueOf(cfg).IsZero() {
		t.Fatal("received a partial configuration after a validation error")
	}
	return err.Error()
}
