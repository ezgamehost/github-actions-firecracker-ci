package config_test

import (
	"fmt"
	"strings"
	"testing"
)

func rejectChanges(t *testing.T, data string, changes map[string][]string) {
	t.Helper()
	for original, replacements := range changes {
		if !strings.Contains(data, original) {
			t.Fatalf("missing field in test input: %q", original)
		}
		for _, replacement := range replacements {
			name := fmt.Sprintf("%.35s to %.35s", original, replacement)
			t.Run(name, func(t *testing.T) {
				reject(t, strings.Replace(data, original, replacement, 1))
			})
		}
	}
}

func TestRejectInvalidDocuments(t *testing.T) {
	data := document("poll", "tests", "repository")
	for name, input := range map[string]string{
		"empty":             "",
		"comment":           "# configuration\n",
		"no mapping":        "[]",
		"malformed":         "bad: [sensitive-value",
		"invalid UTF-8":     data + "# \xff",
		"embedded NUL":      data + "\x00hidden: sensitive-value\n",
		"two documents":     data + "---\n" + data,
		"trailing document": data + "---\n",
		"trailing junk":     data + "---\n[\n",
		"oversize":          data + "#" + strings.Repeat("x", 1<<20),
		"root duplicate":    data + "'version': 1\n",
		"nested duplicate":  data + "    credential: builds\n",
		"non-string key":    data + "    23: sensitive-value\n",
		"merge":             data + "    <<: {name: hidden}\n",
		"unknown key":       data + "    token: sensitive-value\n",
		"wrong case":        data + "    Credential: tests\n",
		"inline secret":     data + "pat: sensitive-value\n",
	} {
		t.Run(name, func(t *testing.T) { reject(t, input) })
	}
	rejectChanges(t, data, map[string][]string{
		"version: 1":       {"", "version: 2", "version: '1'", "version: 1.0", "version: !!int 1"},
		"9007199254740993": {"010", "10_001", "1e3", ".inf", "9223372036854775808", "true"},
		"[linux, FC-BUILD]": {
			"[&os linux, *os, FC-BUILD]", "[123, FC-BUILD]", "[null, FC-BUILD]",
			"[!secret sensitive-value, FC-BUILD]",
		},
	})
}

func TestRejectInvalidHost(t *testing.T) {
	data := document("poll", "tests", "repository")
	rejectChanges(t, data, map[string][]string{
		"state_dir: /host/state": {
			"",
			"state_dir: .",
			"state_dir: /",
			"state_dir: /var/..",
		},
		"host_max_runners: 2":           {"host_max_runners: 0", "host_max_runners: 3"},
		"firecracker:":                  {"unknown:", "firecracker:\n  typo: 1"},
		"binary: /host/bin/firecracker": {"", "binary: firecracker"},
		"kernel: /host/vmlinux":         {"", "kernel: ~/vmlinux", `kernel: "/host/\0kernel"`},
		"rootfs: /host/rootfs.ext4":     {"", "rootfs: ../image.ext4", "rootfs: /host/../etc"},
		"console=ttyS0 reboot=k panic=1": {
			"''",
			"'   '",
			`"line\nbreak"`,
			strings.Repeat("x", 2048),
		},
		"vcpus: 2":         {"vcpus: 0", "vcpus: 65"},
		"memory_mib: 2048": {"memory_mib: -1", "memory_mib: 0"},
		"[fc0, fc1]": {
			"[]", "[fc0]", "[fc0, fc1, fc2]", "[fc0, fc0]", "[fc0, '']",
			"[., ..]", "[fc0, fc/1]", "[fc0, fc 1]", "[fc0, 'fc:1']", "[fc0, abcdefghijklmnop]",
		},
	})
}

func TestRejectInvalidBindings(t *testing.T) {
	data := document("poll", "tests", "repository")
	rejectChanges(t, data, map[string][]string{
		"pat_file: /host/pat": {
			"pat_file: sensitive-value",
			"token: sensitive-value",
			"pat_file: /host/pat\n    app: {}",
		},
		"    app:":             {"    pat_file: /host/pat\n    app:"},
		"Iv1.example":          {"' '", "''", "111", "sensitive-value bad"},
		"installation_id: 456": {"installation_id: 0", "extra: sensitive-value"},
		"/host/key":            {"key.pem"},
		"source: poll": {
			"source: unknown",
			"source: poll\n    hook: ci",
			"source: webhook",
		},
		"credential: tests":  {"credential: absent", ""},
		"runner_group_id: 3": {"runner_group_id: 0", ""},
		"poll_interval: 2m": {
			"",
			"poll_interval: 0s",
			"poll_interval: 10",
			"poll_interval: 999999999h",
		},
		"name: fc-build": {"name: FC-build", "name: ../bad", ""},
		"max_runners: 1": {"", "max_runners: -1", "max_runners: 3"},
		"labels: [linux, FC-BUILD]": {
			"",
			"labels: []",
			"labels: [linux]",
			"labels: [linux, LINUX, fc-build]",
			"labels: [fc-build, ' ']",
			"labels: [fc-build, ' linux']",
			"labels: [fc-build, ' linux']",
		},
		repository:     {"", repository + organization, repository + "    repository_ids: [1]\n"},
		"acme/api":     {"acme", "acme/..", "acme/repo/other", "acme/api?q=1"},
		"owner_id: 12": {"owner_id: 0", "owner_id: 12, owner: acme"},
	})

	org := document("webhook", "builds", "organization")
	rejectChanges(t, org, map[string][]string{
		"repository_ids: [101, 102]": {
			"", "repository_ids: []", "repository_ids: [101, 101]", "repository_ids: [0]",
		},
		"hook: ci": {
			"",
			"hook: absent",
			"hook: ci\n    poll_interval: 1m",
		},
		"organization: {name: acme, id: 12}": {"organization: {name: acme, id: 0}"},
		endpoint:                             {""},
	})
	outbound := document("scale_set", "builds", "organization")
	rejectChanges(t, outbound, map[string][]string{
		"pools:": {endpoint + "pools:"},
		organization: {
			organization + "    repository_ids: [101]\n", organization + "    labels: [fc-build]\n",
		},
	})
}

func TestWebhookAddresses(t *testing.T) {
	base := document("webhook", "tests", "repository")
	for _, addr := range []string{"ci.eu.example.com", "203.0.113.10", "2001:db8::10"} {
		t.Run(addr, func(t *testing.T) {
			cfg := load(t, strings.Replace(base, "hooks.example.com", addr, 1))
			if cfg.Webhook == nil || cfg.Webhook.PublicHost != addr {
				t.Error("lost public webhook address")
			}
		})
	}
	for _, addr := range []string{":443", "localhost:8443", "127.0.0.1:65535"} {
		t.Run(addr, func(t *testing.T) {
			cfg := load(t, strings.Replace(base, "[::]:8443", addr, 1))
			if cfg.Webhook.Listen != addr {
				t.Error("lost local webhook bind address")
			}
		})
	}
	rejectChanges(t, base, map[string][]string{
		"hooks.example.com": {
			"https://hooks.example.com", "hooks.example.com:443", "hooks.example.com/path",
			"'*.example.com'", "bad_name.example.com", "bad..example.com", "-bad.example.com",
			"localhost", "a.lOcaLhost", "host.local", "home.arpa", "hooks.internal",
			"0.0.0.0", "127.0.0.1", "10.0.0.2", "192.168.1.1", "172.16.1.2",
			"169.254.5.1", "100.64.0.1", "198.18.0.1", "240.0.0.1", "224.0.0.1",
			"999.1.2.3", "01.2.3.4", "+1.2.3.4", "'[2001:db8::1]'", "'::1'", "'::'",
			"'::ffff:127.0.0.1'", "fe80::1%eth0", "fd00::1", "ff02::1", "2001:2::1",
		},
		"[::]:8443": {
			"::1:8443", "127.0.0.1:65536", "localhost:0", ":http", "[bad]:443", "1.2.3.4",
		},
	})
}

func TestRequireExactlyOneTLSMode(t *testing.T) {
	data := document("webhook", "builds", "repository")
	const acme = "acme: {email: ops@example.com, state_dir: /host/acme}"
	const pair = "cert_file: /host/chain\n    key_file: /host/tls-key"
	rejectChanges(t, data, map[string][]string{
		acme: {
			"", "cert_file: /host/chain", "key_file: /host/tls-key", pair + "\n    " + acme,
			pair + "\n    insecure: true", "acme: {email: ops@example.com}",
			"acme: {state_dir: /host/acme}", "acme: {email: user@example.com, state_dir: state}",
		},
		"ops@example.com": {"invalid", "ops@-example.com", "@example.com", "ops..user@example.com"},
		"/host/signing":   {"sensitive-value", "''"},
	})
}

const secondPool = `  - name: fc-release
    source: webhook
    credential: builds
    hook: ci
    runner_group_id: 1
    max_runners: 1
    labels: [linux, fc-release]
    organization: {name: ACME, id: 12}
    repository_ids: [9007199254740993]
`

func TestCrossPoolRouting(t *testing.T) {
	first := document("webhook", "builds", "repository")
	// One signed hook can serve several selectors under the same credential.
	load(t, first+secondPool)
	rejectChanges(t, first+secondPool, map[string][]string{
		"name: fc-release":    {"name: fc-build"},
		"max_runners: 1":      {"max_runners: 2", "max_runners: 9223372036854775807"},
		"credential: builds":  {"credential: tests"},
		"[linux, FC-BUILD]":   {"[linux, FC-BUILD, FC-RELEASE]"},
		"[linux, fc-release]": {"[linux, fc-release, fc-build]"},
		"ACME, id: 12":        {"acme, id: 34", "other, id: 12", "other, id: 34"},
		"/host/signing":       {"/host/key"},
		"  hooks:\n":          {"  hooks:\n    release: {secret_file: /host/signing}\n"},
	})

	second := strings.Replace(secondPool, "    organization: {name: ACME, id: 12}\n"+
		"    repository_ids: [9007199254740993]\n", repository, 1)
	load(t, first+second)
	rejectChanges(t, first+second, map[string][]string{
		"acme/api":         {"acme/different"},
		"9007199254740993": {"9007199254740992"},
	})

	release := "  - name: fc-release\n    source: scale_set\n    credential: tests\n" +
		"    runner_group_id: 1\n    max_runners: 1\n" + repository
	load(t, first+release)
	rejectChanges(t, first+release, map[string][]string{
		"[linux, FC-BUILD]": {"[linux, FC-BUILD, fc-release]"},
		"/host/pat":         {"/host/key"},
	})
}
