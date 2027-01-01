package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

func TestSecretsAtStartup(t *testing.T) {
	dir := t.TempDir()
	data := document("webhook", "tests", "repository") + secondPool
	data = strings.Replace(data, "    hook: ci", "    hook: tests", 1)
	data = strings.Replace(
		data,
		"  hooks:\n",
		"  hooks:\n    tests: {secret_file: /host/other}\n",
		1,
	)
	data = strings.Replace(data, "acme: {email: ops@example.com, state_dir: /host/acme}",
		"cert_file: /host/cert\n    key_file: /host/tls-key", 1)
	cfg := load(t, strings.ReplaceAll(data, "/host", dir))

	for _, file := range []string{"key", "pat", "signing", "other"} {
		path := filepath.Join(dir, file)
		checkSecretError(t, cfg)
		writeFile(t, path, "sensitive-value-"+file+"\n")
	}
	// Parsing the App key and loading TLS belong to the adapters. Neither
	// the guest image nor certificate files exist during this check.
	if err := cfg.CheckSecrets(); err != nil {
		t.Fatal(err)
	}

	for _, file := range []string{"key", "pat", "signing", "other"} {
		t.Run(file, func(t *testing.T) {
			path := filepath.Join(dir, file)
			for _, invalid := range []string{"", " \r\n\t", strings.Repeat("x", 1<<20+1)} {
				writeFile(t, path, invalid)
				checkSecretError(t, cfg)
			}
			writeFile(t, path, "sensitive-value-"+file+"\n")
		})
	}

	// Reuse across credential types, between hooks or across trust boundaries
	// must be caught even for separate files with different newline conventions.
	for _, source := range []string{"key", "signing", "other"} {
		writeFile(t, filepath.Join(dir, "pat"), "sensitive-value-"+source+"\r\n")
		checkSecretError(t, cfg)
	}
	writeFile(t, filepath.Join(dir, "pat"), "sensitive-value-pat")
	writeFile(t, filepath.Join(dir, "other"), "sensitive-value-signing")
	checkSecretError(t, cfg)
}

func TestSharedCredential(t *testing.T) {
	dir := t.TempDir()
	data := document("webhook", "builds", "repository") + secondPool
	cfg := load(t, strings.ReplaceAll(data, "/host", dir))
	writeFile(t, filepath.Join(dir, "key"), "sensitive-value-key")
	writeFile(t, filepath.Join(dir, "signing"), "sensitive-value-signing")
	// Both pools share one binding. The unreferenced PAT is not mounted.
	if err := cfg.CheckSecrets(); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(dir, "signing")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "key"), filepath.Join(dir, "signing")); err != nil {
		t.Fatal(err)
	}
	checkSecretError(t, cfg)
}

func TestOutboundSecrets(t *testing.T) {
	dir := t.TempDir()
	cfg := load(t, strings.ReplaceAll(document("poll", "tests", "repository"), "/host", dir))
	path := filepath.Join(dir, "pat")
	writeFile(t, path, "sensitive-value-pat")
	if err := cfg.CheckSecrets(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	checkSecretError(t, cfg)
}

func checkSecretError(t *testing.T, cfg config.Config) {
	t.Helper()
	err := cfg.CheckSecrets()
	if err == nil {
		t.Fatal("accepted missing, invalid or reused secret")
	}
	if strings.Contains(err.Error(), "sensitive-value") {
		t.Fatal("secret value disclosed in error")
	}
}
