// Package runner reconciles GitHub demand with durable VM reservations.
package runner

import (
	"context"
	"errors"
)

// ErrJobUnavailable means GitHub returned 404 for an individual job in a
// verified repository. The job may have been deleted or become inaccessible.
var ErrJobUnavailable = errors.New("GitHub job unavailable")

type Repository struct {
	ID      int64
	OwnerID int64
	Name    string
}

type Job struct {
	RepositoryID int64
	ID           int64
	RunID        int64
	RunAttempt   int64
	RunnerID     int64
	Status       string
	Labels       []string
}

type Delivery struct {
	Hook           string
	ID             string
	InstallationID int64
	OwnerID        int64
	Job            Job
}

type ScaleSnapshot struct {
	Online    bool
	Assigned  int
	Started   []Assignment
	Completed []Assignment
}

type Assignment struct {
	RunnerID  int64
	RequestID int64
}

// Registration carries a single-use configuration. Only ID may be stored.
type Registration struct {
	ID      int64
	Encoded string
}

type Remote struct {
	ID   int64
	Name string
	Busy bool
}

type Registrar interface {
	Register(ctx context.Context, name string) (Registration, error)
	Find(ctx context.Context, name string) (Remote, error)
	Remove(ctx context.Context, id int64) error
}

// Slot reserves a host network device until the VM and writable disk are gone.
type VM struct {
	ID   string
	Slot int
}

type VMStatus string

const (
	Missing VMStatus = "missing"
	Ready   VMStatus = "ready"
	Running VMStatus = "running"
	Exited  VMStatus = "exited"
)

type Host interface {
	Boot(ctx context.Context, vm VM) error
	Start(ctx context.Context, vm VM, encoded string) error
	Inspect(ctx context.Context, vm VM) (VMStatus, error)
	StopIdle(ctx context.Context, vm VM) (bool, error)
	Cleanup(ctx context.Context, vm VM) error
}
