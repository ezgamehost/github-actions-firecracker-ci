package config

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
)

// ReadSecret enforces the same file type and size limits on rotation as at startup.
func ReadSecret(path string) ([]byte, error) {
	return readFile(path)
}

// Private keys and signed webhook routes belong to the App. Installation
// credentials select the account for the token and the events it may consume.
type secretOwner struct {
	label    string
	clientID string
}

func (credential Credential) secretOwner(name string) secretOwner {
	owner := secretOwner{label: "credential " + name}
	if credential.App != nil {
		owner.clientID = credential.App.ClientID
	}
	return owner
}

func (owner secretOwner) matches(other secretOwner) bool {
	return owner.label == other.label || owner.clientID != "" && owner.clientID == other.clientID
}

// CheckSecrets checks the files used at startup without retaining their contents.
// The GitHub and TLS adapters parse and verify their respective keys.
func (cfg Config) CheckSecrets() error {
	files, err := cfg.secretFiles()
	if err != nil {
		return err
	}
	seen := make(map[[sha256.Size]byte]secretOwner)
	for path, owner := range files {
		data, err := ReadSecret(path)
		if err != nil {
			if pathErr, ok := errors.AsType[*os.PathError](err); ok {
				err = pathErr.Err
			}
			return fmt.Errorf("read %s: %w", owner.label, err)
		}
		secret := bytes.TrimSpace(data)
		if len(secret) == 0 {
			return fmt.Errorf("%s: empty secret file", owner.label)
		}
		digest := sha256.Sum256(secret)
		if other, ok := seen[digest]; ok && !owner.matches(other) {
			return fmt.Errorf("%s and %s must have distinct secrets", owner.label, other.label)
		}
		seen[digest] = owner
	}
	return nil
}

// Reject path reuse offline too. Several pools can reference one credential.
func (cfg Config) secretFiles() (map[string]secretOwner, error) {
	files := make(map[string]secretOwner)
	for _, pool := range cfg.Pools {
		credential := cfg.Credentials[pool.Credential]
		path := credential.PATFile
		if credential.App != nil {
			path = credential.App.PrivateKeyFile
		}
		owner := credential.secretOwner(pool.Credential)
		if other, ok := files[path]; ok && !owner.matches(other) {
			return nil, fmt.Errorf("%s and %s must use distinct files", owner.label, other.label)
		}
		files[path] = owner
	}
	if cfg.Webhook != nil {
		for name, hook := range cfg.Webhook.Hooks {
			if other, ok := files[hook.SecretFile]; ok {
				return nil, fmt.Errorf(
					"webhook %s and %s must use distinct files",
					name,
					other.label,
				)
			}
			files[hook.SecretFile] = secretOwner{label: "webhook " + name}
		}
	}
	return files, nil
}
