// Package config loads the host, GitHub credentials and runner pools from YAML.
package config

import "time"

const (
	WebhookSource  = "webhook"
	PollSource     = "poll"
	ScaleSetSource = "scale_set"
)

type Config struct {
	Version        int                   `yaml:"version"`
	StateDir       string                `yaml:"state_dir"`
	HostMaxRunners int                   `yaml:"host_max_runners"`
	Firecracker    Firecracker           `yaml:"firecracker"`
	Credentials    map[string]Credential `yaml:"credentials"`
	Webhook        *Webhook              `yaml:"webhook,omitempty"`
	Pools          []Pool                `yaml:"pools"`
}

type Firecracker struct {
	Binary    string   `yaml:"binary"`
	Kernel    string   `yaml:"kernel"`
	RootFS    string   `yaml:"rootfs"`
	BootArgs  string   `yaml:"boot_args"`
	VCPUs     int      `yaml:"vcpus"`
	MemoryMiB int      `yaml:"memory_mib"`
	Taps      []string `yaml:"taps"`
}

type Credential struct {
	App     *App   `yaml:"app,omitempty"`
	PATFile string `yaml:"pat_file,omitempty"`
}

type App struct {
	ClientID       string `yaml:"client_id"`
	InstallationID int64  `yaml:"installation_id"`
	PrivateKeyFile string `yaml:"private_key_file"`
}

type Webhook struct {
	PublicHost string          `yaml:"public_host"`
	Listen     string          `yaml:"listen"`
	TLS        TLS             `yaml:"tls"`
	Hooks      map[string]Hook `yaml:"hooks"`
}

type TLS struct {
	CertFile string `yaml:"cert_file,omitempty"`
	KeyFile  string `yaml:"key_file,omitempty"`
	ACME     *ACME  `yaml:"acme,omitempty"`
}

type ACME struct {
	Email    string `yaml:"email"`
	StateDir string `yaml:"state_dir"`
}

type Hook struct {
	SecretFile string `yaml:"secret_file"`
}

type Pool struct {
	Name          string        `yaml:"name"`
	Source        string        `yaml:"source"`
	Hook          string        `yaml:"hook,omitempty"`
	PollInterval  time.Duration `yaml:"poll_interval,omitempty"`
	Credential    string        `yaml:"credential"`
	Repository    *Repository   `yaml:"repository,omitempty"`
	Organization  *Organization `yaml:"organization,omitempty"`
	RepositoryIDs []int64       `yaml:"repository_ids,omitempty"`
	RunnerGroupID int64         `yaml:"runner_group_id"`
	Labels        []string      `yaml:"labels,omitempty"`
	MaxRunners    int           `yaml:"max_runners"`
}

type Repository struct {
	Name    string `yaml:"name"`
	ID      int64  `yaml:"id"`
	OwnerID int64  `yaml:"owner_id"`
}

type Organization struct {
	Name string `yaml:"name"`
	ID   int64  `yaml:"id"`
}
