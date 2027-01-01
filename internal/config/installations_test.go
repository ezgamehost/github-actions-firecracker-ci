package config_test

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

func appInstallations() string {
	const additional = `  release:
    app: {client_id: Iv1.example, installation_id: 789, private_key_file: /host/key}
`
	first := document("webhook", "builds", "repository")
	first = strings.Replace(first, "  tests:", additional+"  tests:", 1)
	second := strings.NewReplacer(
		"credential: builds", "credential: release",
		"ACME, id: 12", "beta, id: 13",
		"9007199254740993", "71",
	).Replace(secondPool)
	return first + second
}

func TestInstallationsShareAppKeyAndHook(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "signing"), "sensitive-value-signing")
	writeFile(t, filepath.Join(dir, "key"), "sensitive-value-key\n")
	data := strings.ReplaceAll(appInstallations(), "/host", dir)
	cfg := load(t, data)
	if err := cfg.CheckSecrets(); err != nil {
		t.Fatal(err)
	}

	// Two mounts of the same signing key also work, including while one rotates.
	mirror := filepath.Join(dir, "mirror")
	cfg = load(t, strings.Replace(data, filepath.Join(dir, "key"), mirror, 1))
	for _, contents := range []string{"sensitive-value-key\r\n", "sensitive-value-rotated"} {
		writeFile(t, mirror, contents)
		if err := cfg.CheckSecrets(); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, mirror, "sensitive-value-signing")
	checkSecretError(t, cfg)
}

func TestInstallationIsolation(t *testing.T) {
	data := appInstallations()
	rejectChanges(t, data, map[string][]string{
		"credential: release":  {"credential: builds", "credential: tests"},
		"installation_id: 789": {"installation_id: 456"},
		"beta, id: 13":         {"ACME, id: 12"},
		"/host/signing":        {"/host/key"},
		"repository_ids: [71]": {"repository_ids: [9007199254740993]"},
	})

	// The same account under a second name for the same installation is ambiguous.
	alias := strings.Replace(data, "beta, id: 13", "acme, id: 12", 1)
	reject(t, strings.Replace(alias, "installation_id: 789", "installation_id: 456", 1))

	// A separate key cannot authorize another App to receive the original hook.
	distinct := strings.Replace(data, "/host/key", "/host/other", 1)
	reject(t, strings.Replace(distinct, "Iv1.example", "Iv1.different", 1))
}

func TestUnrelatedAppsCannotReuseKeys(t *testing.T) {
	dir := t.TempDir()
	data := strings.Replace(appInstallations(), "Iv1.example", "Iv1.different", 1)
	data = strings.Replace(data, "  hooks:\n", "  hooks:\n    api: {secret_file: /host/api}\n", 1)
	data = strings.Replace(data, "hook: ci", "hook: api", 1)
	reject(t, data)

	distinct := strings.Replace(data, "/host/key", "/host/other", 1)
	cfg := load(t, strings.ReplaceAll(distinct, "/host", dir))
	for _, file := range []string{"signing", "api", "key", "other"} {
		writeFile(t, filepath.Join(dir, file), "sensitive-value-"+file)
	}
	if err := cfg.CheckSecrets(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "other"), "sensitive-value-key\r\n")
	checkSecretError(t, cfg)
}

func TestConfigurationRoundTrip(t *testing.T) {
	example, err := config.Load("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	checkRoundTrip(t, example)
	checkRoundTrip(t, load(t, appInstallations()))
	checkRoundTrip(t, load(t, document("scale_set", "builds", "organization")))
	poll := document("poll", "tests", "repository")
	for _, duration := range []string{"1s", "2m", "90s", "1h", "3661s"} {
		t.Run(duration, func(t *testing.T) {
			checkRoundTrip(t, load(t, strings.Replace(poll, "2m", duration, 1)))
		})
	}
	rejectChanges(t, poll, map[string][]string{
		"2m": {"0m0s", "0h0m0s", "2s1m", "2m1m", "1m-1s", "1m0.1s"},
	})
}

func checkRoundTrip(t *testing.T, cfg config.Config) {
	t.Helper()
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg, load(t, string(data))) {
		t.Error("configuration changed after marshaling and loading")
	}
}
