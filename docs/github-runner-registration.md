# GitHub runner registration

Run one controller on a Firecracker host. Each pool gets one source of job
demand, one GitHub credential and a limit on concurrent microVMs. A host can
run all three sources at once. Each VM starts a [just-in-time (JIT) runner][jit]
that can execute at most one job.

## Choosing a source

| Pool source | How the controller learns about work | Inbound traffic |
| --- | --- | --- |
| `webhook` | Signed [workflow job events][events] with a periodic recovery scan | HTTPS on 443 |
| `poll` | Scheduled REST queries for queued jobs on regular runners | None |
| `scale_set` | Long polling on GitHub's [Runner Scale Set Client][sdk] | None |

Each source can use a GitHub App or a personal access token (PAT) at
repository or organization scope on GitHub.com. Choose `poll` for regular
runners behind a firewall. Choose `scale_set` to let GitHub assign work
to a named pool and report how many runners it needs.

## Configuration and routing

The [example YAML](../config.example.yaml) shows three pools on one host.
Use `firecracker-ci --check --config PATH` for offline validation. The
[embedded schema](../internal/config/schema.json) also works in YAML editors.
The loader checks references, limits and routing, rejects unknown fields
and duplicate keys, and requires a single source and scope per pool.

Run `firecracker-ci --config PATH` to start the controller. It checks secret
files, local host requirements and listener settings before contacting GitHub.
Keep secret files readable only by the service account. Use a private local
`state_dir` with mode 0700. The [host and guest guide](firecracker.md)
covers disk, network, image and process requirements.

- Give each pool a unique lowercase name. In the example, workflows
  use `runs-on: fc-build`, `runs-on: fc-test` or `runs-on: fc-release`.
  Webhook and poll pools require their name in the job's labels and must
  offer every requested label. Compare labels without regard to case. A
  scale set advertises only its name. Reject overlapping selectors at startup
  and ignore jobs naming multiple pools.
- A single job can appear in all three feeds. Only the selected source may
  add demand to a pool. During migration, drain the old pool before changing
  its source. Never switch sources or credentials on error.
- Bind each pool to a credential and one registration scope. Verify names
  against immutable IDs. For an organization using webhooks or REST polling,
  require `repository_ids` as an explicit allowlist for discovery. Build API
  requests from verified configuration. Pause on a transfer or mismatch.
- Use the pool's group and labels and the host's guest image. Queued jobs can
  lack a group ID. Start with trusted private repositories and [restrict
  organization runner groups][groups] to approved repositories and workflows.
  Use repository scope where group access cannot be restricted. Labels alone
  cannot enforce access control.
- Require positive pool limits whose sum fits `host_max_runners`. Each scale
  set can then advertise capacity the host can actually supply.

## Credentials and permissions

Prefer a [GitHub App installation][app] for scoped, renewable access. Keep
the signing key on the controller. For REST calls, exchange a short-lived
App JWT for an installation token. Cache it in memory per installation and
permission scope, refresh before expiry and invalidate on revocation. For a
PAT, load the token from its secret file and reload on rotation. Pause the
affected pools if access is revoked. Multiple installations of one App
can share its private key and webhook. Configure a separate credential with
the correct installation ID for each account.

| Registration scope | App or fine-grained PAT | Classic PAT |
| --- | --- | --- |
| Repository | Repository Administration, read/write | `repo` |
| Organization | Organization Self-hosted runners, read/write | `admin:org` |

Follow GitHub's [runner API permissions][runners] and [scale set authentication
guide][auth]. Include repository Metadata read for the App. A PAT owner needs
admin access to the registration scope. Add `repo` to a classic PAT when
accessing private repositories. Webhook and poll pools need repository
Actions read for [job queries][jobs] and the App's webhook subscription.

## Public HTTPS endpoint

Start the listener only if a pool selects `webhook`. Set `webhook.public_host`
to a customer domain or a public IP. The controller prints the HTTPS URL for
each configured hook. It binds `listen` locally, which can differ from the
public address. Route public TCP port 443 to that socket.

| `public_host` | Generated GitHub delivery URL | Network setup |
| --- | --- | --- |
| `hooks.example.com` | `https://hooks.example.com/webhooks/github/ci` | Point DNS to the host. |
| `203.0.113.10` | `https://203.0.113.10/webhooks/github/ci` | Assign or forward the IP. |

Both addresses are illustrative. Supply the public IP or manage DNS and
network forwarding yourself. The controller runs the HTTPS server and
manages certificates. It does not allocate addresses or modify DNS. Use only a hostname or IP here. Reject schemes, ports, paths
and wildcards. Bracket IPv6 literals when building the URL. Never derive
the public URL from incoming HTTP headers.

Serve only webhook routes over TLS 1.2 or newer. Keep GitHub's [certificate
verification][delivery] enabled. Serve the configured chain by default even
for clients that omit SNI when connecting by IP. Support two exclusive modes.

- **Existing certificate.** Load `cert_file` and `key_file` together. Verify
  the chain, expiry and [matching DNS or IP subject alternative name][san].
  Reload replacements atomically and keep the old pair only while valid.
- **Automatic certificate.** Replace the example's `tls` block with the
  following to request a Let's Encrypt certificate via [TLS-ALPN-01][challenge].
  Pass TLS through to the controller on port 443, including ACME challenges.
  Enabling ACME registers an account and accepts the [Let's Encrypt
  subscriber agreement](https://letsencrypt.org/repository/). Use it only
  if authorized to accept those terms for the configured host.

  ```yaml
  tls:
    acme:
      email: ops@example.com
      state_dir: /var/lib/firecracker-ci/acme
  ```

Order only for the configured host. Use the default ACME profile for DNS
names and the `shortlived` profile for [IP certificates][ip-cert], which last
160 hours. Keep the ACME state directory private (0700). The service stores the
account key and certificate bundle there. Schedule
early renewal and retry with backoff. Monitor certificate errors in the
service logs. Without a valid certificate the listener refuses deliveries.
A replacement after expiry triggers a job rescan.

## Webhook pools

Subscribe the [GitHub App][app-hook] to `workflow_job`, or have an administrator
[create a repository or organization webhook][create-hook] for a PAT pool.
Choose JSON and set the matching hook secret in GitHub. A PAT authorizes
outbound API calls only. Each hook has its own independent secret.

1. Accept JSON at `POST /webhooks/github/{hook}`. Look up the configured
   secret by route. Limit body size and request time. [Verify HMAC-SHA256][verify]
   over the raw bytes against `X-Hub-Signature-256` with a constant-time
   comparison before decoding. Reject missing or bad signatures and malformed
   input. Handle signed pings without scheduling work.
2. Check the event, action, repository and owner IDs. For App deliveries,
   require the configured installation ID in the signed payload. Ignore
   unrelated events and repositories. Never select a credential by a name
   or URL in the request.
3. In one transaction deduplicate `(hook, X-GitHub-Delivery)`, update the job
   and mark its pool for reconciliation. Return 202 after commit, within
   [GitHub's ten-second window][delivery]. Return 503 on storage failure.
   Registration and VM startup run outside the request.

## Job state and REST polling

Key jobs by `(repository.id, workflow_job.id)`. Keep the run ID and attempt for
recovery. Deduplicate by job state even when the delivery ID changes.

| Action | Effect |
| --- | --- |
| `waiting` | Record the job without reserving capacity. |
| `queued` | Count one eligible job, regardless of repeated deliveries. |
| `in_progress` | Remove queued demand. Bind a known runner ID to the actual job. |
| `completed` | Remove demand for any conclusion. Keep a terminal record to reject late events. |

Confirm [current job status][jobs] before acting on a replay or possible
requeue. GitHub [chooses the runner][routing]. Track assignments on owned
runners even when the job lacks the pool selector. If job A caused a VM to
boot and job B claimed it, cancelling A must leave B running.

For `source: poll`, scan at startup and every `poll_interval` (for example,
`60s`). For a polling-only host, keep the `fc-test` pool in the example and
remove the `webhook` section and unused credentials. No public address, TLS
certificate or webhook secret is required. Webhook pools run the same scan
on startup and every five minutes because GitHub [does not retry failed
deliveries automatically][redelivery].

1. List each allowed repository's [active workflow runs][runs]. Include
   in-progress runs because they can contain queued jobs. Paginate and
   split time windows when a filtered query reaches 1,000 results.
2. Fetch the [jobs for the current run attempt][jobs]. Apply the same
   label rules and job transitions as webhook deliveries. Refresh tracked
   jobs individually when they disappear. A partial scan cannot prove
   cancellation. The controller checks the stored job revision before applying
   a REST response to avoid undoing a newer webhook. A 404 for one job in a
   verified repository sets that job aside until it reappears. A failure
   to verify the repository pauses the pool.
3. Share overlapping scans per credential and repository and use
   conditional GETs where available. Respect [GitHub's rate limits][retry]
   and pause new registrations if demand cannot be confirmed.

## Scale set pools

The scale set adapter uses GitHub's public preview [Go client][sdk]
v0.5.0, which [requires Go 1.27.3][module].

1. Construct the [client][client] with the configured App installation or
   PAT. Let it handle token exchanges. Resolve the set by scope, group and
   name. Create it once, persist its ID and verify ownership on restart.
   Refuse to adopt a conflicting set.
2. Open one message session per set. Advertise `max_runners`. In the
   [listener callback][listener], call `AcquireJobs` with the request IDs
   of available jobs we can take. Record start and completion messages by
   set, request and runner ID. Persist the update before returning success
   so the listener can acknowledge it. Replaying a batch must be safe.
3. Use `Statistics.TotalAssignedJobs` from the initial session and subsequent
   snapshots. This includes running jobs. Individual messages can be truncated
   or repeated. An empty long poll leaves the last target unchanged.
4. On disconnect, pause new starts until a fresh session supplies statistics.
   Discard an in-flight JIT response from a previous session, cancel pending
   guest handshakes and verify immutable scope IDs on reconnect. Leave existing jobs running. Close
   the session on shutdown and retain the set for restart.

## From demand to a runner

Use a local SQLite database for one controller per host. Store job state,
delivery IDs, scale set snapshots and VM reservations. Reconcile a pool after
each committed update, at startup and when a VM changes state.

- Webhook and REST pools target **queued jobs plus busy runners**.
- Scale sets target **total assigned jobs**.

In one transaction, count supply and reserve any shortfall up to the pool
limit. Count reserved, booting, registering, idle and busy runners as supply.
Stopping VMs still occupy slots. Pause replacements for ambiguous registrations
until their outcome is known. A set with three assigned jobs, one busy VM
and one booting VM needs one more VM.

1. Commit each reservation with a unique runner name and VM ID before making
   external calls. Boot a clean guest. When it is ready, confirm queued work
   via REST or check the latest scale set target. Release surplus reservations
   before requesting credentials.
2. For regular runners, send the name, configured `runner_group_id` and
   `labels` to the appropriate [JIT endpoint][runners].

   ```text
   POST /repos/{owner}/{repo}/actions/runners/generate-jitconfig
   POST /orgs/{org}/actions/runners/generate-jitconfig
   ```

   For a scale set, call `GenerateJitRunnerConfig` on the set's client with
   its ID and the reserved runner name. Both paths return a runner ID and
   an encoded JIT configuration. Persist only the ID from that response.
3. Deliver the configuration once to the intended guest over its
   private vsock connection. Start the runner once. Exclude secrets from
   logs, database records, images and snapshots. Keep the App key, PAT,
   TLS key and webhook secrets on the host.
4. Track the actual assignment by runner ID. After the runner exits, destroy
   the VM and its writable storage. Let busy runners finish when demand falls.
   Retire surplus idle runners only after the guest confirms it has stopped
   accepting work without starting a job.

If JIT creation times out, look up the reserved name before trying again.
Disable blind retries of creation requests, including SDK retries. On restart,
compare reservations with live VMs and GitHub registrations. Remove an orphan
only after verifying ownership, scope and that its VM is gone. If a response
was lost, discard that reservation after cleanup and obtain a fresh JIT
configuration if demand remains. An empty response to a name lookup starts
a 30-second grace period. The controller requires another negative lookup
after that period before replacing an uncertain registration. Investigate
ownership errors in the logs before making manual changes.

During an API outage the controller can still discard exited guests' local
disks. It retains the reservation for verified remote cleanup. Delivery IDs
and completed or unavailable jobs are retained for seven days. A cleanup
runs on startup and every six hours.

## Implementation and verification

Run `make check`, `make race` and `make coverage` from the repository root.
The contract tests exercise GitHub REST and the scale set SDK against local
HTTP fixtures. The end-to-end tests pass signed TLS requests and polling
results through SQLite, the Firecracker driver and a guest worker. They use
a process stand-in for the VMM. See [host verification](firecracker.md)
for the real VM smoke test.

Before enabling production registration, use a private sandbox repository
to verify the following with the actual network, image and credentials.

- A custom domain and a bare IP both pass certificate checks. A mismatched
  certificate, invalid signature or wrong installation creates no demand.
- Replayed, reordered and missed events converge on one job. Cancelling a
  job leaves a VM running a different job intact.
- A poll-only host opens no port. Pagination, rate limits and partial scans
  preserve tracked work. Scale set redelivery and empty polls preserve counts.
- Concurrent arrivals respect the cap. A crash after JIT creation leaves no
  duplicate runner. One job consumes one VM and no credential appears in logs.

[jit]: https://docs.github.com/en/actions/reference/security/secure-use#using-just-in-time-runners
[events]: https://docs.github.com/en/webhooks/webhook-events-and-payloads#workflow_job
[sdk]: https://github.com/actions/scaleset/blob/v0.5.0/README.md
[groups]: https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/manage-access
[app]: https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/authenticating-as-a-github-app-installation
[runners]: https://docs.github.com/en/rest/actions/self-hosted-runners
[auth]: https://docs.github.com/en/actions/how-tos/manage-runners/use-actions-runner-controller/authenticate-to-the-api
[jobs]: https://docs.github.com/en/rest/actions/workflow-jobs
[delivery]: https://docs.github.com/en/webhooks/using-webhooks/best-practices-for-using-webhooks
[san]: https://pkg.go.dev/crypto/x509#Certificate.VerifyHostname
[challenge]: https://letsencrypt.org/docs/challenge-types/#tls-alpn-01
[ip-cert]: https://letsencrypt.org/2026/01/15/6day-and-ip-general-availability
[app-hook]: https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/using-webhooks-with-github-apps
[create-hook]: https://docs.github.com/en/webhooks/using-webhooks/creating-webhooks
[verify]: https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries
[routing]: https://docs.github.com/en/actions/reference/runners/self-hosted-runners#routing-precedence-for-self-hosted-runners
[redelivery]: https://docs.github.com/en/webhooks/testing-and-troubleshooting-webhooks/redelivering-webhooks
[runs]: https://docs.github.com/en/rest/actions/workflow-runs#list-workflow-runs-for-a-repository
[retry]: https://docs.github.com/en/rest/using-the-rest-api/best-practices-for-using-the-rest-api
[listener]: https://github.com/actions/scaleset/blob/v0.5.0/listener/listener.go
[client]: https://github.com/actions/scaleset/blob/v0.5.0/client.go
[module]: https://github.com/actions/scaleset/blob/v0.5.0/go.mod
