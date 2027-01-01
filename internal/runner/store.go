package runner

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

//go:embed schema.sql
var schema string

type store struct {
	db   *sql.DB
	lock *os.File
}

func openStore(cfg config.Config) (*store, error) {
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		return nil, err
	}
	lock, err := lockDir(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	file := url.URL{Scheme: "file", Path: filepath.Join(cfg.StateDir, "controller.db")}
	// The driver may replace a connection after a cancellation. Apply these
	// settings to each new handle, including during a fast process restart.
	file.RawQuery = url.Values{
		"_pragma": {"busy_timeout(2000)", "foreign_keys(ON)", "synchronous(FULL)"},
	}.Encode()
	db, err := sql.Open("sqlite", file.String())
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	db.SetMaxOpenConns(1)
	state := &store{db: db, lock: lock}
	if err := state.setup(cfg); err != nil {
		return nil, errors.Join(err, state.close())
	}
	return state, nil
}

func lockDir(dir string) (*os.File, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("state_dir %q must be a private directory (0700)", dir)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "controller.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("cannot lock state directory: %w", err), lock.Close())
	}
	return lock, nil
}

func (s *store) close() error { return errors.Join(s.db.Close(), s.lock.Close()) }

func (s *store) write(ctx context.Context, update func(*sql.Tx) error) error {
	// Wait for the single connection with the caller's deadline. Once a
	// transaction starts, finish its rollback here before releasing the lock.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = update(tx); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *store) setup(cfg config.Config) error {
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	return s.write(context.Background(), func(tx *sql.Tx) error {
		if err := verifyReservations(tx, cfg); err != nil {
			return err
		}
		// A previous process's snapshots cannot authorize new starts.
		if _, err := tx.Exec("UPDATE pools SET online = 0"); err != nil {
			return err
		}
		for _, pool := range cfg.Pools {
			if err := bindPool(tx, pool); err != nil {
				return err
			}
		}
		return nil
	})
}

func identity(pool config.Pool) string {
	if repo := pool.Repository; repo != nil {
		return fmt.Sprintf(
			"%s/repo/%d/%d/%d",
			pool.Source,
			repo.OwnerID,
			repo.ID,
			pool.RunnerGroupID,
		)
	}
	return fmt.Sprintf("%s/org/%d/%d", pool.Source, pool.Organization.ID, pool.RunnerGroupID)
}

func verifyReservations(tx *sql.Tx, cfg config.Config) error {
	scopes := make(map[string]string)
	for _, pool := range cfg.Pools {
		scopes[pool.Name] = identity(pool)
	}
	rows, err := tx.Query(`
        SELECT pool, identity, slot, tap
        FROM reservations JOIN pools ON pool = name`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pool, scope, tap string
		var slot int
		if err := rows.Scan(&pool, &scope, &slot, &tap); err != nil {
			return err
		}
		if scopes[pool] != scope || slot < 0 || slot >= cfg.HostMaxRunners ||
			cfg.Firecracker.Taps[slot] != tap {
			return fmt.Errorf("drain pool %q before changing its scope or TAP devices", pool)
		}
	}
	return rows.Err()
}

func bindPool(tx *sql.Tx, pool config.Pool) error {
	scope := identity(pool)
	// Never carry jobs or scale-set ownership across a scope change.
	const reset = `
        DELETE FROM jobs WHERE pool = ?1 AND EXISTS
            (SELECT 1 FROM pools WHERE name = ?1 AND identity <> ?2)`
	if _, err := tx.Exec(reset, pool.Name, scope); err != nil {
		return err
	}
	if pool.Organization != nil && pool.Source != config.ScaleSetSource {
		ids, err := json.Marshal(pool.RepositoryIDs)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM jobs WHERE pool=? AND repository NOT IN
            (SELECT value FROM json_each(?))`, pool.Name, string(ids))
		if err != nil {
			return err
		}
	}
	const upsert = `
        INSERT INTO pools(name, identity) VALUES (?, ?)
        ON CONFLICT(name) DO UPDATE SET identity = excluded.identity, set_id = 0, assigned = 0
        WHERE identity <> excluded.identity`
	_, err := tx.Exec(upsert, pool.Name, scope)
	return err
}

func (s *store) prune(ctx context.Context) error {
	// A replay beyond the retention window still requires a live job check before JIT.
	const cleanup = `
        DELETE FROM deliveries WHERE received < unixepoch('now', '-7 days');
        DELETE FROM jobs WHERE status IN ('completed', 'unavailable')
            AND updated < unixepoch('now', '-7 days')`
	_, err := s.db.ExecContext(ctx, cleanup)
	return err
}
