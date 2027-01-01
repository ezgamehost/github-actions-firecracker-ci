package config

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// The schema checks individual fields. These constraints span pools, host
// resources or values that require a stricter check than a schema format.
func (cfg Config) validate() error {
	if len(cfg.Firecracker.Taps) != cfg.HostMaxRunners {
		return errors.New("firecracker.taps must contain one TAP per host_max_runners slot")
	}
	if cfg.Webhook != nil {
		if err := cfg.Webhook.validate(); err != nil {
			return err
		}
	}
	names := make(map[string]bool)
	remaining := cfg.HostMaxRunners
	for _, pool := range cfg.Pools {
		if names[pool.Name] {
			return fmt.Errorf("duplicate pool name %q", pool.Name)
		}
		names[pool.Name] = true
		if pool.MaxRunners > remaining {
			return errors.New("sum of pool max_runners exceeds host_max_runners")
		}
		remaining -= pool.MaxRunners
	}
	if err := cfg.validateRouting(names); err != nil {
		return err
	}
	secrets, err := cfg.secretFiles()
	if err != nil {
		return err
	}
	if cfg.Webhook != nil {
		if owner, ok := secrets[cfg.Webhook.TLS.KeyFile]; ok {
			return fmt.Errorf("webhook TLS key and %s must use distinct files", owner.label)
		}
	}
	return cfg.validateScopes()
}

func (cfg Config) validateRouting(names map[string]bool) error {
	hookCredentials := make(map[string]secretOwner)
	for _, pool := range cfg.Pools {
		credential, ok := cfg.Credentials[pool.Credential]
		if !ok {
			return fmt.Errorf("pool %q references an unknown credential", pool.Name)
		}
		if pool.Source == WebhookSource {
			if _, ok := cfg.Webhook.Hooks[pool.Hook]; !ok {
				return fmt.Errorf("pool %q references an unknown hook", pool.Name)
			}
			owner := credential.secretOwner(pool.Credential)
			if prior, ok := hookCredentials[pool.Hook]; ok && !owner.matches(prior) {
				return fmt.Errorf("hook %q must use one PAT credential or GitHub App", pool.Hook)
			}
			hookCredentials[pool.Hook] = owner
		}
		if err := pool.validateLabels(names); err != nil {
			return fmt.Errorf("pool %q: %w", pool.Name, err)
		}
	}
	return nil
}

func (pool Pool) validateLabels(names map[string]bool) error {
	labels := make(map[string]bool)
	for _, label := range pool.Labels {
		if strings.TrimSpace(label) != label {
			return errors.New("labels cannot have surrounding whitespace")
		}
		label = strings.ToLower(label)
		if labels[label] {
			return errors.New("duplicate label ignoring case")
		}
		if names[label] && label != pool.Name {
			return errors.New("labels cannot include another pool's name")
		}
		labels[label] = true
	}
	if pool.Source != ScaleSetSource && !labels[pool.Name] {
		return errors.New("labels must include the pool name")
	}
	return nil
}

// GitHub verifies live identities at startup. Catch contradictory bindings
// offline, including allowlists that assign one repository to different owners.
func (cfg Config) validateScopes() error {
	owners := newIdentities()
	repositories := newIdentities()
	repoOwners := make(map[int64]int64)
	for _, pool := range cfg.Pools {
		var owner string
		var ownerID int64
		repoIDs := pool.RepositoryIDs
		if repo := pool.Repository; repo != nil {
			if !repositories.bind(repo.Name, repo.ID) {
				return fmt.Errorf("pool %q: conflicting repository name or ID", pool.Name)
			}
			owner, _, _ = strings.Cut(repo.Name, "/")
			ownerID = repo.OwnerID
			repoIDs = []int64{repo.ID}
		} else {
			owner, ownerID = pool.Organization.Name, pool.Organization.ID
		}
		if !owners.bind(owner, ownerID) {
			return fmt.Errorf("pool %q: conflicting owner name or ID", pool.Name)
		}
		for _, id := range repoIDs {
			if previous, ok := repoOwners[id]; ok && previous != ownerID {
				return fmt.Errorf("pool %q: conflicting repository owner", pool.Name)
			}
			repoOwners[id] = ownerID
		}
	}
	return cfg.validateInstallations()
}

// A GitHub installation belongs to one App on one account. Multiple pools
// targeting that installation should all reference the same credential.
func (cfg Config) validateInstallations() error {
	type account struct {
		clientID string
		ownerID  int64
	}
	byInstallation := make(map[int64]account)
	byAccount := make(map[account]string)
	for _, pool := range cfg.Pools {
		app := cfg.Credentials[pool.Credential].App
		if app == nil {
			continue
		}
		target := account{clientID: app.ClientID}
		if pool.Repository != nil {
			target.ownerID = pool.Repository.OwnerID
		} else {
			target.ownerID = pool.Organization.ID
		}
		if prior, ok := byInstallation[app.InstallationID]; ok && prior != target {
			return fmt.Errorf("pool %q: conflicting App or installation owner", pool.Name)
		}
		if prior, ok := byAccount[target]; ok && prior != pool.Credential {
			return fmt.Errorf("pool %q: reuse one App credential per account", pool.Name)
		}
		byInstallation[app.InstallationID] = target
		byAccount[target] = pool.Credential
	}
	return nil
}

type identities struct {
	byName map[string]int64
	byID   map[int64]string
}

func newIdentities() identities {
	return identities{byName: make(map[string]int64), byID: make(map[int64]string)}
}

func (ids identities) bind(name string, id int64) bool {
	name = strings.ToLower(name)
	if previous, ok := ids.byName[name]; ok && previous != id {
		return false
	}
	if previous, ok := ids.byID[id]; ok && previous != name {
		return false
	}
	ids.byName[name], ids.byID[id] = id, name
	return true
}

func (webhook Webhook) validate() error {
	if !publicHost(webhook.PublicHost) {
		return errors.New("webhook.public_host must be a public DNS name or public IP")
	}
	listen := strings.TrimPrefix(webhook.Listen, "localhost")
	if strings.HasPrefix(listen, ":") {
		listen = "0.0.0.0" + listen
	}
	if addr, err := netip.ParseAddrPort(listen); err != nil || addr.Port() == 0 {
		return errors.New("webhook.listen must specify a local address and port from 1 to 65535")
	}
	return nil
}

// IsGlobalUnicast also includes some special-purpose networks. Keep the
// documentation prefixes available for example configurations and offline tests.
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2002::/16"),
}

func publicHost(host string) bool {
	ip, err := netip.ParseAddr(host)
	if err != nil {
		// The schema has checked DNS syntax. No DNS lookups in offline mode.
		host = strings.ToLower(host)
		for _, suffix := range []string{
			".localhost", ".local", ".localdomain", ".internal", ".lan", ".home", ".corp",
			".arpa", ".onion", ".invalid", ".test", ".example", ".alt",
		} {
			if strings.HasSuffix(host, suffix) {
				return false
			}
		}
		return true
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	for _, prefix := range nonPublic {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
