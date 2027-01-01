-- The exclusive process lock and one database connection serialize mutations.
PRAGMA journal_mode = WAL;

CREATE TABLE IF NOT EXISTS pools (
    name TEXT PRIMARY KEY,
    identity TEXT NOT NULL,
    set_id INTEGER NOT NULL DEFAULT 0,
    generation INTEGER NOT NULL DEFAULT 0,
    online INTEGER NOT NULL DEFAULT 0,
    assigned INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS deliveries (
    hook TEXT NOT NULL,
    delivery TEXT NOT NULL,
    received INTEGER NOT NULL DEFAULT (unixepoch()),
    PRIMARY KEY (hook, delivery)
);

CREATE TABLE IF NOT EXISTS jobs (
    pool TEXT NOT NULL REFERENCES pools(name),
    repository INTEGER NOT NULL,
    job_id INTEGER NOT NULL,
    run_id INTEGER NOT NULL,
    attempt INTEGER NOT NULL,
    verified INTEGER NOT NULL,
    revision INTEGER NOT NULL DEFAULT 1,
    status TEXT NOT NULL,
    runner_id INTEGER NOT NULL,
    updated INTEGER NOT NULL DEFAULT (unixepoch()),
    PRIMARY KEY (pool, repository, job_id)
);

CREATE INDEX IF NOT EXISTS jobs_by_status ON jobs(pool, status);

CREATE TABLE IF NOT EXISTS reservations (
    id TEXT PRIMARY KEY,
    pool TEXT NOT NULL REFERENCES pools(name),
    slot INTEGER NOT NULL UNIQUE,
    tap TEXT NOT NULL,
    registering INTEGER NOT NULL DEFAULT 0,
    runner_id INTEGER NOT NULL DEFAULT 0,
    assignment INTEGER NOT NULL DEFAULT 0,
    finished INTEGER NOT NULL DEFAULT 0,
    first_absent INTEGER NOT NULL DEFAULT 0,
    changed INTEGER NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS owned_runners ON reservations(pool, runner_id)
    WHERE runner_id > 0;
