# Worker protocol v1

**Status:** **frozen**, 2026-11-15 (the maintainers). It's r2: r1 went through an independent contract and security review, and its 17 findings are folded in here. Frozen means: the W2 slices (W2a `cmd/dd-worker`, W2b the server hub plus REST, W2c the console) build against this file in parallel, and nobody changes it without Main Dev re-approving. A change after the freeze is a new capability (§10), never an edit to a v1 frame.

**Parent spec:** `worker-agent.md` (a control-plane design doc, not published) §3.2–3.4, D1–D8, and the answers to Q3 and Q4 (§11). Where names differ, this file supersedes the parent's §5 contract diff (for example `adapter_unavailable` replaces `runner_unavailable`). **Seam it carries:** `internal/exec` `JobSpec` / `Event` / `Control` as merged in W1a (`05ee5f7`), plus the W2 additions in §8.

**Conventions:**
- Frame keys are `snake_case`.
- Embedded `exec` types keep their Go JSON tags **exactly as they are**: `JobSpec`, `Event`, `Control` and their children are camelCase, while `Defect`, `Batch`, `RepoEntry`, `VerifyCommand`, `TestRun` and `RunStep` are snake_case. Implementers must not normalise them.
- "Must", "must not" and "may" are normative.

## 1. Transport

| Item | Rule |
|---|---|
| Endpoint | `wss://<PUBLIC_ORIGIN>/worker/v1/ws`. In the Mac dev loop, `ws://127.0.0.1:<port>/…` is allowed only when the server runs `AUTH=none` on loopback |
| Who dials | The worker, always |
| Auth | `Authorization: Bearer dd_wrk_<secret>` on upgrade; the enrol socket uses `Bearer dd_wjn_<secret>` (§3). A cookie or ingest token gets 401 |
| Redirects | The worker must refuse any 3xx |
| Route | `/worker/` is auth kind `worker` in `internal/api/routes.go`; `isAPIPath` covers it |
| First frame | `hello` (or `enroll`) within **10 s** of upgrade, else close 1008 |
| Frames | Text, UTF-8 JSON, one object per frame, **≤ 1 MiB**. A single `exec.Event` must be **≤ 768 KiB**: the worker truncates oversized string fields (§6.2) and never emits a larger event. A frame over 1 MiB gets `error {code:"frame_too_large"}`, then a close with 1009 |
| Envelope | `{"v":1,"type":"<type>", …}` |
| Sockets | One per worker. A newer authenticated socket for the same worker replaces the old (§4.5) |
| Close codes | 1000 normal; 1008 policy or auth; 1009 too big; 4000 `replaced`; 4001 `revoked`; 4002 `protocol_unsupported`; 4003 `org_mismatch` (the `hello.policy.orgs` doesn't contain the credential's org) |

**HTTPS side-channel** (§7):
- base `https://<PUBLIC_ORIGIN>/worker/v1/`;
- `Authorization: Bearer dd_wjt_<secret>`, a job-scoped token.

## 2. Decoding and validation

- **Lenient on unknown keys** in frames and embedded `exec` types.
- **Strict on required keys and types:** violations get `error {code:"bad_frame", ref_type, detail}`, and the frame is ignored. Three within 60 s close the socket with 1008.
- **Unknown `type`:** the receiver ignores it and sends `error {code:"unknown_type"}` once per type per socket.
- **Enums:** an unknown value in an optional field is ignored; in a required field it's `bad_frame`.
- **Times** are RFC 3339 UTC; **durations** are integer seconds, `*_sec`.
- **Ids** (`job_id`, `lease_id`, `request_id`, `worker_id`) must match `^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`, so no `.` or `:`, and never `.`/`..`.
- **`sha256`** values are 64 lowercase hex characters.
- **Path-ish fields:** `Worktrees[].Repo`, `RepoEntry.Name`, `EvidenceRef.Path`, `HarvestFile.Filename` and every file in a `ship` list must be relative, with no `..` segment, no leading `/` or `\`, and no NUL, and each segment must match `^[A-Za-z0-9._-]+$`. A violation in a spec makes the worker refuse it (`bad_spec`); in an event, the server refuses it (`bad_frame`) and writes nothing. The worker also resolves every path it builds and checks it stays under that job's dir.
  - **Files inside a repo** (additive, worker 0.2.0-rc6): a `ship` control's `repos[].files` follow the app's own naming, so their segments match `^[A-Za-z0-9._+@()\[\]~-]+$` (`workerproto.ValidRepoFilePath`), for route files such as `src/routes/[id]/+page.svelte`, `src/routes/(app)/+layout.svelte` and `app/@modal/page.tsx`. They still have no empty, `.` or `..` segment, no segment starting with `-`, no leading `/`, no `\` and no NUL. The worker stages them as literal paths (`GIT_LITERAL_PATHSPECS`), so `[id]` is never a glob. A worker before rc6 refuses such a control `bad_frame`; every other path-ish field keeps the stricter rule.
- **Duplicate job ids:** `exec.Event.jobId` and `exec.Control.jobId` must equal the frame's `job_id`, else `bad_frame`.

## 3. Enrolment (one-shot socket)

1. An org admin creates a join token in Settings → Workers: `dd_wjn_…`, single use, 1 hour, bound to that org, stored as SHA-256.
2. On the host: `dd-worker init --server <origin> --join-token-stdin`.
3. The worker dials with `Bearer dd_wjn_…` and sends `{"v":1,"type":"enroll","hostname":"worker-1","machine_id_hash":"<sha256 of /etc/machine-id>","version":"0.1.0","os":"linux","arch":"arm64"}`.
4. The server, in one transaction:
   - marks the join token used;
   - creates or updates the worker (same org plus same `machine_id_hash` means the same `worker_id`);
   - revokes every previous credential of that worker and ends its live leases `worker_lost` (a re-enrolled machine has lost its state);
   - mints a credential, storing only its hash;
   - writes an audit row.

   It replies once, `{"v":1,"type":"enrolled","worker_id":"wrk_…","org_id":"org_…","credential":"dd_wrk_…"}`, and closes with 1000. A bad, used or expired token gets close 1008 with no frame.
5. The worker writes the credential atomically (temp, fsync, rename), mode 0600, before exiting 0.

## 4. Session

### 4.1 Handshake

Worker → server:

```json
{"v":1,"type":"hello","worker_id":"wrk_…","version":"0.1.0","protocol":1,"capabilities":["blobs.v1"],
 "max_jobs":1,"busy_job_ids":["bjob_…"],
 "adapters":[{"name":"claude","version":"2.1.292","credential_mode":"api_key","ready":true,"min_ok":true,"reason":""}],
 "tools":[{"name":"git","version":"2.47.1","ready":true,"reason":""},{"name":"gh","version":"2.62.0","ready":false,"reason":"signed_out"}],
 "policy":{"valid":true,"enabled":true,"orgs":["org_…"],"adapters":["claude","grok"],"allow_verify_commands":true,"allow_ship":false,
           "repos":["https://github.com/more-than-code/*"],"min_sandbox":"strict","max_turns":200,"max_wall_sec":2700}}
```

**The server must check:**
- `worker_id` equals the credential's worker, else close 1008;
- `policy.orgs` contains the credential's org, else close 4003;
- `adapters` has at most 8 entries;
- `tools`, when present, has at most 8 entries, each named `git`, `gh` or `browser` (`browser` since 0.2.0-rc3, §15), else close 1008 (`bad hello`). A hello without `tools` (a worker older than N5) is accepted;
- each `busy_job_ids` entry is a lease held **by this worker** in this org. Others are ignored, and the server sends `lease_lost` for each.

**Field rules:**
- `protocol` is the highest the worker speaks. The server answers with the one it chose, or closes 4002.
- `adapters[].ready` comes from the readiness check run **under the exact child env a job would get**. Its `reason` is one of `missing`, `too_old`, `signed_out`, `no_key`, `unsupported_os`.
- `tools` (optional, added 2026-11-17 as N5; protocol stays 1) says whether the host can clone (D1) and ship (D2). The worker checks them under the env its own clone and push get (`git.HostToolEnv`, git with hooks off), from `/`, at hello and every 5 minutes (never before an `accept`: `gh auth status` may go to the network, and the offer has a 30 s answer window):
  - `git`: `git --version` (`missing`; `too_old` under 2.32.0, raised from 2.25.0 in W3: the pinned worktree git needs `GIT_CONFIG_GLOBAL`), then a GitHub route: `git config --get-urlmatch credential.helper https://github.com` names `gh auth git-credential`, or `SSH_AUTH_SOCK` is set; else `no_git_helper`;
  - `gh`: `gh --version` (`missing`; `too_old` under 2.0.0), then `gh auth status --hostname github.com` exits 0; else `signed_out`.

  Only `name`, `version`, `ready` and `reason` are sent: never a token, an account name or gh's output. `tools` is display only; the server stores it in `workers.status_doc` and does not schedule on it.
- **`busy_job_ids` lists every job with a live agent child OR any unacked spool entry, OR an unacked `control_result`** (§6.3). A worker that restarted lists only jobs whose spool or results remain; jobs whose child died with it are reported as in §6.4.
- `policy` is informational for the server, which uses it to schedule. **The worker enforces its own policy regardless** (§6.5).

Server → worker: `{"v":1,"type":"hello_ok","protocol":1,"heartbeat_sec":20,"server_time":"…","capabilities":["blobs.v1"]}`. The server stops processing the replaced socket before it sends `hello_ok` on the new one. After `hello_ok`:
- the server re-attaches leases (§5.3);
- the worker replays its spool;
- the server redelivers unanswered controls (§6.3).

### 4.2 Liveness and status

- **Ping:** `ping {job_ids:[…]}` / `pong {}`. The worker pings every `heartbeat_sec`, and `job_ids` (at most `max_jobs` entries) renews only leases held by this worker.
- **Offline:** no frame for 60 s.
- **Status:** worker → server `status {adapters, tools, policy, max_jobs, busy_job_ids}`, sent on any change and after every readiness re-check (every 5 minutes, and before each `accept`). `tools` is optional and follows the §4.1 rules; it is refreshed on hello and by the 5-minute re-check only, so a pre-accept status carries the last result. A status that breaks the rules is answered `bad_frame` and not saved.

### 4.3 Credential rotation (no gap, no lockout)

1. Server → `rotated {credential:"dd_wrk_B"}`. The server sends it every 30 days, or on an admin's demand.
2. The worker renames its current file to `env.prev` (holding A), writes B to `env` atomically, then sends `rotate_ack {}`.
3. On `rotate_ack`, the server revokes every credential of this worker older than B.

- **On dial,** the worker tries `env`, then `env.prev`. A successful auth with a pending credential (B) counts as an implicit `rotate_ack`.
- **Re-sending a rotation** mints a new pending credential C, but **never revokes a previously issued pending one**. At most 2 are pending, and a pending credential not used within 7 days expires.
- **Hard cutoff:** the superseded credential A is revoked no later than 7 days after the first `rotated`, acked or not.
- The worker deletes `env.prev` after a successful dial with `env`.

### 4.4 Revocation

- **Server side:** an admin revoke closes the socket with 4001. The server ends the worker's live leases `worker_lost` and revokes its `dd_wjt_` job tokens. Later upgrades get 401.
- **Worker side, on 4001 or 401:**
  - it sends SIGINT, then SIGKILL after 3 s, to every agent child;
  - it deletes its credential files, its job tokens and its spool;
  - it keeps worktrees on disk, for the owner to inspect;
  - it exits non-zero without retrying.

### 4.5 Replaced sockets

- On close 4000, the worker waits at least 60 s with jitter before redialling. If it's replaced 3 times within 10 minutes, it exits non-zero: two hosts are sharing one credential, and the owner must re-enrol one of them.
- An offer is bound to the socket it was sent on. An `accept` on another socket gets `lease_lost`.

## 5. Jobs

### 5.1 Scheduling

- **Candidates:** the org's online workers that meet every one of these:
  - `policy.valid` and `policy.enabled`;
  - every repo of the app matches `policy.repos` (§6.5 canonical match);
  - outstanding offers plus busy jobs under `max_jobs`;
  - the adapter rule (Q4) holds.
- **Q4, adapter rule:**
  - the app's agent setting is **empty**: a candidate needs at least one adapter that is both ready and in `policy.adapters`. The worker picks the first ready one in `policy.adapters` order that confines its agent (below). Its default order is `claude, grok, codex, antigravity`.
  - the setting is **set**: that adapter must be ready **and** allowed by `policy.adapters`. There is no fallback.
  - either way, the worker runs only an adapter that puts the job's deny lists and egress allowlist into its CLI's sandbox (`agentadapter.Confines`; today `claude` only), because the agent shares the worker's uid. It declines any other with `policy_denied`, on a fresh offer and on a resume.
- **Choice:** the candidate with the fewest active jobs; ties go to the earliest `last_seen`.
- **No candidate:** the job stays `queued`, `queued_reason:"no_worker"`, with a `queued_detail` naming why (for example `worker-1: claude signed_out`).
- **Declines:** a `decline` or a timeout excludes that worker for that job, and the server tries the next candidate. Once every candidate has declined, the job is `queued no_worker` with the decline reasons in `queued_detail`. It's re-tried when any worker sends `status` or `hello`.
- **Sticky:** Resume, the reviewer and shipping go to the worker that started the job. If that worker is offline or revoked, the API answers 409 `worker_unavailable`.

### 5.2 Offer, validate, accept

Server → worker:

```json
{"v":1,"type":"offer","job_id":"bjob_…","lease_id":"ls_…","lease_until":"…","adapter":"claude","model":"",
 "mode":"fresh","spec_url":"/worker/v1/jobs/bjob_…/spec","job_token":"dd_wjt_…"}
```

- **Before answering,** the worker **must** fetch and validate the spec (`GET spec_url`; the token is valid from offer time) and apply its policy (§6.5).
- It then answers **within 30 s** with `accept {job_id, lease_id}`, or with `decline {job_id, lease_id, reason}`. `reason` is one of `busy`, `adapter_unavailable`, `policy_denied`, `secret_missing`, `bad_spec` or `internal`, plus `model_not_allowed` from worker 0.2.0-rc4 (§8 item 10).
- Blob downloads, the D1 clone and cutting worktrees happen **after** `accept`.
- With no answer in 30 s, the offer is withdrawn, and a late `accept` gets `lease_lost`. The worker must not start a job until its `accept` has drawn no `lease_lost` within 5 s, or until the first `ack` for it arrives.

### 5.3 Lease

- A lease lasts 120 s. It's renewed by every `progress` frame and by every `ping` that lists the job.
- **Server restarts don't count:**
  - on boot, the server sets every live lease's `lease_until = now + 120 s` and runs no lapse sweep before then;
  - a lease counts down only while the server is up.

  A reconnect after a server restart is a re-attach (below).
- **Lapse:** the server ends the job `failed` with reason `worker_lost` and doesn't re-queue it. The operator can Rerun.
- **Re-attach:** for each valid `busy_job_ids` entry whose lease hasn't lapsed, including a job that already sent `done` and isn't acked yet, the server sends `lease {job_id, lease_id, lease_until, job_token}`, with the **same** `lease_id` and a fresh `job_token`, and the worker resumes streaming from its spool.
- **A frame for a lapsed or unknown lease** gets `error {code:"lease_lost", job_id, lease_id}`. The worker then:
  - stops that job's agent child, if any;
  - drops **only that job's** spool entries and stored control results;
  - **keeps its worktrees** for a later Rerun or `discard`.

  A `done` arriving after its lease lapsed is discarded, and the job stays `worker_lost`.

### 5.4 Job token

- `dd_wjt_` tokens are stored as SHA-256 and scoped to one job.
- **Expiry:** the current `lease_until`. A renewal extends it, and a previously issued token stays valid until its own expiry. After `done` is acked, it ends 10 minutes later.
- **Fresh tokens** arrive in `offer`, `lease` and `control` frames that need HTTPS (`resume`). The worker always uses the newest one.
- **Revocation:** a worker revocation revokes all of them (§4.4).

## 6. Streaming, control and policy

### 6.1 Progress and ack

Worker → server: `{"v":1,"type":"progress","job_id":"…","lease_id":"…","seq":42,"events":[<exec.Event>, …]}`

- `seq` is per job, starts at 1, has no gaps, and increases by 1 per frame. Batches hold at most 64 events or 1 s, split so a frame stays ≤ 1 MiB.
- **Spool:** each frame is written to the spool (mode 0600) **before** it's sent, and kept until acked.
  - A worker whose spool exceeds **200 MiB** declines new offers `busy`. If one running job alone exceeds it, the worker ends that job `done {state:"failed", line:"spool_full: …"}`.
  - The **24 h** cap applies only to entries of jobs that already ended (their `done` was spooled) and are still unacked. Those are dropped after 24 h, and the server will have marked the job `worker_lost`.
- **Server side:** the server applies a frame's events **and** updates `job_leases.last_seq` in **one transaction**, and sends `{"v":1,"type":"ack","job_id":"…","seq":42}` only after commit. Acks are cumulative.
- **Idempotent:**
  - a `seq` ≤ `last_seq` is re-acked and ignored;
  - a gap gets `error {code:"seq_gap", job_id, expected}`;
  - after any rejection of a job's frame (`seq_gap`, `blob_missing`, `bad_frame`), the server applies **no later frame for that job** until the worker resends from `expected`.
- **Last event:** a job's last event is `exec.Event{kind:"done"}`. After acking it, the server ends the lease; the worker deletes that job's spool entries and keeps the worktrees until `discard`.

### 6.2 Size limits inside events

- **Strings:** any string field in an `exec.Event` over 256 KiB is truncated by the worker to 256 KiB, and a `log` line `field truncated: <path>` is emitted. This covers the `VerificationRun` output tails, `HarvestedDefect.Note` and test-step `Actual`.
- **Images and notes:** these travel as blobs (§7). Inline `Data` is never sent remotely.

### 6.3 Control (durable, idempotent)

Server → worker:

```json
{"v":1,"type":"control","job_id":"…","lease_id":"…","request_id":"rq_…","control":<exec.Control>,"job_token":"dd_wjt_…"}
```

| `control.kind` | Params (in `exec.Control`, §8.5) | `control_result.result` |
|---|---|---|
| `cancel` | none | `{}`. Events end with `done {state:"cancelled"}` within 5 s |
| `resume` | `specUrl` (the next run's spec, fetched with the frame's `job_token`; never inline) | `{}`. A new `progress` stream continues the job's `seq` |
| `ship_preview` | none | `{"repos":[{"repo":"…","files":["…"],"message":"…"}]}` |
| `diff` | `repo` | `{"repo":"…","diff":"…","truncated":false}`, with `diff` ≤ 512 KiB |
| `ship` | `repos:[{repo, files[], message, title, body, author?}]` | `{"prs":[<job.prs[] entry: kind:"pr", repo, branch, base, status, url, ghNumber, ghState, error>]}` |
| `discard` | none | `{}`. Worktrees and handoff are removed |

- **Commit author** (additive, worker 0.2.0-rc9): a `ship` repo may carry `author: {name, email}`. The worker commits with that author and keeps Defect Drainer (`dd-worker@users.noreply.defectdrainer.com`) as the committer; without it, both stay Defect Drainer. A name of 1 to 100 and an email of 3 to 254 characters, with no control character, `<` or `>`, an email with one `@` and no space; otherwise that repo's entry fails with `invalid commit author` and nothing is committed. The server sets it so a deploy check that admits only known accounts (Vercel on a private repo) accepts the commit. A worker before rc9 ignores the field and commits as Defect Drainer.
- **Ship pushes what was reviewed** (worker 0.2.0-rc10, DEF-…-2svt): when the run's review ran and nothing changed the worktrees during it, the worker records each worktree's HEAD and a digest of its files (the review's own manifest). A `ship` then captures the worktree again and, on any difference in the files, or a HEAD other than the reviewed one or a commit an earlier `ship` of this job made on it, fails that repo's entry with `worktree changed since review: <files|HEAD|reason>` and commits nothing. A new fix run clears the record; a run with review off or a review that saw a change records nothing, and its ship is not checked. Additive: the error is a per-repo ship error as before.
- **With `gittoken.v1` (§14), a `ship` pushes only**: the worker answers per repo `{repo, branch, base, pushed, head_sha, error}`, and the server opens or updates the PR through the GitHub API and fills `job.prs[]`. The `gh pr create` path below is the pre-`gittoken.v1` behaviour.
- **Ship is PR-only in v1:** push plus `gh pr create` from the worker, per D2. The Mac's `base_source=local` merge has no remote equivalent. A `ship` for a repo whose entry is `local` gets `ok:false, code:"bad_spec"`.

Worker → server: `{"v":1,"type":"control_result","job_id":"…","request_id":"rq_…","ok":true,"result":{…},"code":"","detail":""}`

- **Durable:** the worker persists each `control_result`, keyed by `request_id`, **before** sending it. It keeps it until `control_ack {job_id, request_id}` arrives.
- **Idempotent:** a repeated `request_id` is answered from the stored result and **never executed twice** (no second push or PR).
- **Redelivery:** after a re-attach, the server resends every control that has no `control_result`, with the same `request_id`. That includes an unanswered `cancel`.
- **Leases for controls:** shipping and discard on a finished job need a lease. The server first sends a 120 s `lease` frame for it.
- **Offline worker:** the API answers 409 `worker_unavailable` and nothing is sent.

### 6.4 Worker restart

On start, for each job dir with no live agent child:
- if its spool holds a `done`, the job is listed in `busy_job_ids` and replayed;
- otherwise, the worker appends `exec.Event{kind:"done", done:{state:"failed", line:"worker_restarted: agent child lost"}}` to the spool and lists the job.

Either way, the worktrees stay for Resume or Rerun.

### 6.5 Host policy is the worker's call (the server can't widen it)

The worker applies its `policy.toml` to **every** `JobSpec`, including each `resume` spec, before it acts:

| Spec input | Worker rule |
|---|---|
| repos (`RepoEntry.URL`) | Canonicalise first: scheme `https` or `ssh`/`git@` only; no userinfo; no `ext::`, `file:` or a leading `-`; lowercase host; strip a trailing `.git`. Then the host must match exactly, and the path is compared segment by segment, where `*` matches **one** segment. No match means `decline policy_denied` |
| `AppSettings.Sandbox` | Effective sandbox = the stricter of the spec's and `policy.min_sandbox` (order: `read-only` > `strict` > `workspace`) |
| `Caps`, `AppSettings.MaxTurns` | Clamped to `policy.max_turns` and `policy.max_wall_sec` |
| `adapter`, `model` | `adapter` must be in `policy.adapters` and ready. `model` must match `^[A-Za-z0-9._/-]{0,64}$` and must not start with `-`. With `policy.allowed_models` (0.2.0-rc4) the model must be listed exactly, else `decline model_not_allowed`; an empty model is declined for `claude` and `antigravity` and allowed for `grok` |
| `VerifyCommands` | These are **arbitrary shell chosen by org admins**. From 0.2.0-rc9 they run only in the verify sandbox (§19). With `policy.verify_commands = "off"` (or, without that key, the deprecated `allow_verify_commands = false`) the job runs without verify, logs "verify skipped by host policy", and emits `verification {ran:false}`; while the sandbox's self-test fails, the same with `verify_sandbox_unavailable`. Before rc9 they ran unsandboxed, only with `allow_verify_commands` |
| `ship` control | Only if `allow_ship`; otherwise `control_result {ok:false, code:"policy_denied"}` |
| `AppSettings.agentHosts` (§15) | Empty: the job's sandbox may reach `policy.agent_allowed_domains`. Otherwise only the hosts in both lists; each dropped host is a job-log line |
| `AppSettings.browser` (§15) | Kept only with `policy.agent_browser`, a ready browser, a complete socket scan, adapter `claude` and kind `batch_fix`; otherwise cleared, with a job-log line naming why |
| `AppSettings.jobStack` (§17) | Kept only when `browser` is kept; otherwise cleared with `previewEnv` and `previewTimeoutSec`, with the job-log line `job stack off: browser jobs only`. Kept services that need Postgres need `policy.agent_postgres` and a ready `postgres` tool, else `decline policy_denied` |
| invalid or non-root-owned `policy.toml` | `policy.valid:false`; every offer is declined `policy_denied` |

### 6.6 Secrets on the host (D5)

- **`secret_missing`** is decided **only** from `TestRunSpec.SecretEnv`, the one variable this job needs. If it's absent from `/etc/dd-worker/secrets.env`, the offer is declined `secret_missing`.
- **The deny set is the worker's own.** It takes every name in `secrets.env` except `SecretEnv` and the chosen adapter's own key, plus the spec's `StripEnv`; names that aren't valid env-var names are ignored. The server builds `StripEnv` **from the job's org only**.
- **Never sent or stored:** no secret value appears in a frame, the spool, an event or a log (`redact.Exact`).

## 7. HTTPS: spec and blobs

| Method and path | Body | Notes |
|---|---|---|
| `GET /worker/v1/jobs/{job_id}/spec` | → `exec.JobSpec` (remote shape, §8) | Valid from offer time. The same 404 is returned for another job's id or an unknown one |
| `GET /worker/v1/jobs/{job_id}/blobs/{sha256}` | → bytes | 404 unless this job's spec references that hash |
| `PUT /worker/v1/jobs/{job_id}/blobs/{sha256}` | bytes | Harvest images and notes. See the rules below |
| `POST /worker/v1/jobs/{job_id}/git-token` | `{"repo","access"}` → `{"token","expires_at","url"}` | `gittoken.v1` only. See §14 |

**Rules for `PUT` blobs:**
- **Allowed types:** `image/png`, `image/jpeg`, `image/webp`, `image/gif` and `text/plain`.
- **Checks:** the server sniffs the magic bytes (415 on a mismatch; SVG always 415) and verifies the hash (400 `hash_mismatch`).
- **Caps:** per file, intake's limit (413); per job, 200 blobs and 100 MiB (413 `job_blob_limit`). A repeat `PUT` is idempotent.
- **Storage key** includes the job (`job_blobs(job, sha256)`), so no cross-job existence oracle. The server stores the sniffed type and serves blobs to the console with `X-Content-Type-Options: nosniff` as an attachment.
- **Upload order:** an event may reference a blob only after its `PUT` returned 2xx. An event naming an unknown hash gets `error {code:"blob_missing", job_id, sha256}`. The worker re-uploads, then resends from that `seq` (§6.1).

## 8. W2 changes to the `internal/exec` types (additive)

These close the local-only assumptions in W1a's seam. The `local` transport keeps today's behaviour.

1. **Server-local fields are omitted from a remote spec:**
   - `JobSpec.Handoff` and `DefectsRoot`;
   - `Worktrees[].WorktreeAbs` and `PrimaryAbs`;
   - `Defect.Path` and `Batch.Path`.
2. **Worker-side derivation:**
   - handoff `{state}/jobs/<job_id>/handoff`;
   - clone `{state}/repos/<sha256 of canonical URL>` (D1);
   - worktrees `{state}/jobs/<job_id>/worktrees/<repo>`;
   - evidence materialised at `{state}/jobs/<job_id>/evidence/<EvidenceRef.Path>`, so `DefectsRoot` = `{state}/jobs/<job_id>/evidence`.
3. **Worktree fields in a remote spec:**
   - the **server** assigns `Worktrees[].Branch` (`dd/<job_id>/<repo>`) and sets `RepoURL` (canonical), `BaseSource:"origin"` and the base branch;
   - the **worker** resolves `BaseRef` from its clone after a fetch.

   If the base is missing, the job ends `done {state:"failed", line:"base_missing: <repo> <branch>"}`. `base_source:"local"` is refused for remote jobs (`bad_spec`).
4. **Blobs:**
   - `EvidenceRef.SHA256` is required for remote jobs;
   - `HarvestFile` gains `sha256` and `size`;
   - `HarvestedDefect` gains `noteSha256` and `noteSize` (the note can go as a blob when over 64 KiB).

   Remote events omit `data`; `local` keeps it inline.
5. **`Control`** gains `requestId`, `specUrl`, `repo` and `repos []ShipRepo{repo, files, message, title, body}` (§6.3). New kinds: `ship_preview`, `diff`, `ship`, `discard`.
6. **Adapter choice (Q4):** `JobSpec` gains `adapter` (empty means the worker picks, per §5.1) and `model`. Resume and Rerun specs carry the adapter that **started** the job.
7. **Seq:** `seq` stays at frame level only. `exec.Event` is unchanged.
8. **Remote job fixes (worker 0.2.0-rc2, additive; old peers ignore every field under §2):**
   - `JobSpec.Caps.agentMaxCostUsd` (number, optional): the per-job agent cost cap. The worker lowers it to policy `max_cost_usd` when that is smaller; with none from the server it uses the policy value, else 5. The loop counts the job's total, Resumes included.
   - `JobSpec.Project.verifySkipped` (string, optional, `"host policy"`) and `verifySkippedCommands` (number, optional): set **only by the worker** at offer when policy `allow_verify_commands` is false and the spec had verify commands. A value from the server is dropped. Such a run records `verification {ran:false, skippedReason}` and its harvest has `allowResolve:false`, so no defect resolves.
   - `VerificationRun.skippedReason` (string, optional).
   - `AgentRun.stoppedBy` gains `blocked` (a `BLOCKED: <reason>` line in `NOTES.md`), `no_progress` (two iterations in a row changed nothing and left the same artifacts missing) and `budget` (the cost cap was reached). A stop of any of these still verifies, reviews and harvests, like `iterations`. The loop checks, first match wins: `exit`, `artifacts`, `blocked`, `no_progress`, `budget`, `wall`, `iterations`.
   - `AgentRun.stopReason` (string, optional): the agent's reason for `blocked`, at most 200 characters.
   - `JobSpec.Project.sandbox`: for any adapter but grok the worker narrows it to `strict` (and `simulatorWrites` to false) at offer.
9. **Worker browser (worker 0.2.0-rc3, additive, `browser.v1`, §15):** `JobSpec.Project` gains `browser` (bool), `previewCmd`, `previewUrl` (strings) and `agentHosts` (string list), all optional.
10. **Agent model and cost by model (worker 0.2.0-rc4, additive; old peers ignore every field under §2):**
    - `JobSpec.model` now reaches Claude as `--model <model>`, for the implementer and every review lens; an empty model passes no flag (the CLI's default). The server resolves the default (`sonnet`); the worker adds none.
    - Hello and status `policy` gain `allowed_models` (string list, at most 16, each matching the `model` pattern): policy `allowed_models`. Omitted when unset, which means any model. Display only: the worker enforces it (§6.5).
    - Decline reason `model_not_allowed`: the job's model is not in `allowed_models`. A server before rc4 accepts any non-empty reason.
    - `AgentRun.costByModel`, `Review.costByModel` and each lens's `costByModel` (object, optional): `{"<model>": {"costUsd": number, "inputTokens": number, "outputTokens": number}}`. From Claude's result `modelUsage`, keyed by `canonicalModel` when present, else the map key; `inputTokens` excludes cache reads and writes. Cost no model was reported for (grok, a prior record from before rc4, a key that isn't a valid model name) is under `"unknown"`, so the values sum to `totalCostUsd`. `AgentRun.costByModel` is cumulative across iterations, Resumes and Reruns, like `totalCostUsd`; `Review.costByModel` sums the lenses. The cost cap stays on the total.

11. **Verify a submitted ref (worker after 0.2.0-rc4, additive, `verify_submitted.v1`, §16):** `JobSpec.mode` gains `verify_submitted`; `JobSpec` gains `submittedRefs` and the worker-derived `baselineWorktrees`; `Status` gains `submittedHeads`.
12. **Policy version and manager link (worker 0.2.0-rc6, additive; old peers ignore every field under §2):**
    - Hello and status `policy` gain `hash` (64 lowercase hex): the sha256 of the `policy.toml` bytes the worker loaded, sent whenever it read the file, valid or not, so a server can show the policy version and a host manager can compare it with the file it applied. Omitted when there is no file.
    - They gain `managed_url` (string): policy `managed_url`, where a host manager edits the file (https only, a host, at most 512 bytes, no user or password, no space or control character; `workerproto.ValidManagedURL`). Sent only with a valid policy; omitted when unset. Display only: a server drops a value that fails the same rule before showing it as a link.
    - No hash or other fact of `secrets.env` is ever reported.
13. **Sandboxed verify (worker 0.2.0-rc9, additive, `verify_sandbox.v1`, §19; old peers ignore every field under §2):**
    - Hello gains `verify_sandbox` (object, optional): `{"ready": bool, "reason": "<token>: <detail>"}`, the last self-test, for display (`reason` omitted when ready). `ready` is true exactly when `capabilities` lists `verify_sandbox.v1`. It is a top-level field, not a `tools[]` entry: a server before rc9 refuses unknown tool names (§4.1) but ignores unknown fields, so an rc9 worker connects to it unchanged.
    - Hello and status `policy` gain `verify_commands` (`"sandbox"` or `"off"`): policy `verify_commands`. Omitted with an invalid policy. `allow_verify_commands` stays in the block, now `verify_commands == "sandbox"`, for servers before rc9.
    - `JobSpec.Project.verifySkipped` and `VerificationRun.skippedReason` gain `verify_sandbox_unavailable`, besides `"host policy"` (now set by `verify_commands = "off"`). Either way no defect resolves from the run.
    - `VerifyResult` and `VerificationRun` are otherwise unchanged.
14. **Per-job limits (worker 0.2.0-rc10, additive, `job_limits.v1`, §20; old peers ignore every field under §2):**
    - Hello gains `job_limits` (object, optional): `{"enforced": bool, "memory_bytes": int, "tasks": int, "cpu_percent": int, "reason": "<detail>"}`. `enforced` is true exactly when `capabilities` lists `job_limits.v1`; the numbers are then the limits each job's cgroup gets (omitted: not limited). Otherwise `reason` says why. Display only in v1: a server need not schedule on it.

## 9. Errors and job reasons

**Frame `error` codes:**
- `bad_frame`;
- `unknown_type`;
- `frame_too_large`;
- `lease_lost`;
- `seq_gap`;
- `blob_missing`;
- `not_owner`;
- `internal`.

**Job reasons:** a failed job's reason is the **normative prefix** `"<code>: "` on `Done.Line` (and `Status.Error`), as `exec` does today. Additive job JSON: `worker:{id,name}`, `queued_reason`, `queued_detail`.

| Where | Code | When |
|---|---|---|
| Start fix, Resume, Rerun, Create PRs, diff, discard | 409 `worker_unavailable` | sticky worker offline or revoked |
| `queued_reason` | `no_worker` | no candidate, or all declined (§5.1) |
| reason | `worker_lost` | lease lapsed, or worker re-enrolled or revoked |
| reason | `worker_restarted` | agent child lost in a worker restart |
| reason | `secret_missing` | `SecretEnv` absent on the host |
| reason / decline | `policy_denied` | host policy refuses |
| reason | `adapter_unavailable` | chosen adapter went not-ready |
| decline | `model_not_allowed` | the job's model is not in policy `allowed_models` (0.2.0-rc4) |
| decline | `policy_denied` | the job's stack needs Postgres and the host has no `agent_postgres` (detail `no Postgres (policy)`), or its `postgres` tool isn't ready (detail `postgres not ready: <reason>`) (§17) |
| reason | `base_missing` | base branch absent in the worker's clone |
| reason | `lfs_missing` | the repo uses Git LFS and the host has no `git-lfs` (W3, additive) |
| reason | `spool_full` | one job exceeded the spool cap |
| reason | `agent_auth` | unchanged |
| reason | `submitted_ref_missing` | `verify_submitted` (§16): the remote has no such ref, or a commit-id ref resolved to another commit |
| reason | `no_merge_base` | `verify_submitted` (§16): the submitted commit shares no history with the base |

**Policy reasons** (`dd-worker policy check`, the hello `policy` block's reason; additive in 0.2.0-rc2): `bad_agent_allowed_domains` (not exact lowercase hostnames, a wildcard, an IP address, a duplicate, or more than 16) and `bad_max_cost_usd` (not 1 to 100). A worker before 0.2.0-rc2 reports both keys as `unknown_key`.

Additive in 0.2.0-rc3 (§15): `bad_agent_browser` (not an absolute, clean path; or an existing file that isn't a regular executable owned by root, or is group- or world-writable) and `bad_agent_deny_sockets` (a path that isn't absolute and clean, `/`, a duplicate, or more than 32). A worker before 0.2.0-rc3 reports both keys as `unknown_key`.

Additive in 0.2.0-rc4: `bad_allowed_models` (an empty list, an empty or invalid name, a duplicate, or more than 16). A worker before 0.2.0-rc4 reports the key as `unknown_key`.

Additive in 0.2.0-rc6 (§17): `bad_agent_postgres` (not an absolute, clean path; or an existing directory that isn't owned by root or is group- or world-writable, or whose `initdb`, `pg_ctl` or `postgres` isn't a regular executable owned by root and writable only by root). A worker before 0.2.0-rc6 reports the key as `unknown_key`.

Additive in 0.2.0-rc9 (§19): `bad_verify_commands` (not `"sandbox"` or `"off"`). A worker before 0.2.0-rc9 reports the key as `unknown_key`. `allow_verify_commands` stays a valid key until 1.0: without `verify_commands`, false means `"off"` and true means `"sandbox"`.

Additive in 0.2.0-rc6: `bad_managed_url` (not an https URL with a host, longer than 512 bytes, with a user or password, or with a space or control character). A worker before 0.2.0-rc6 reports the key as `unknown_key`. The reasons above are what the hello `policy` block carries; `dd-worker policy check --file` prints each as one `bad_*` line, adding the prefix to the ones without it (`bad_parse`, `bad_unknown_key`, `bad_orgs_empty`, `bad_not_root`, `bad_group_writable`, `bad_world_writable`); see the host setup guide.

## 10. Capabilities

- **Names:** a capability is a lowercase dotted name with a version, for example `blobs.v1`.
- **Gating:** a gated frame or field is sent only if both `hello` lists name it. Absent means the old behaviour, and a v1 worker keeps working when the server adds one. Criterion 11 is tested with a fake server and a fake worker.
- **Baseline:** every v1 worker must advertise `blobs.v1`. Since N6, the server offers remote jobs only to workers that also advertise `gittoken.v1` (§14). Future additions (`sse_log`, `codex_adapter`, `multi_job`, …) are new capabilities. Since the worker after 0.2.0-rc4, `verify_submitted.v1` (§16) gates the `verify_submitted` mode. Since 0.2.0-rc6, `job_stack.v1` (§17) gates the job-stack spec fields. Since 0.2.0-rc7, `project_keys.v1` (§18) says which spec keys a worker reads. Since 0.2.0-rc7, `signin_random.v1` (§17) gates a generated Stack sign-in password. Since 0.2.0-rc9, `verify_sandbox.v1` (§19) says the worker can run a project's verify commands; unlike the others, the worker lists it only while a self-test passes. Since 0.2.0-rc10, `job_limits.v1` (§20) says the per-job limits are enforced, and `job_messages.v1` (§21) gates the `message` and `interrupt` controls, `JobSpec.messaging`, the `chat` mode and the message events. Since 0.2.0-rc10, `self_update.v1` (§23) gates `hello_ok.target_release`.  Since 0.2.0-rc11, `eval.v1` (§24) gates the `eval` job kind.

## 11. Security and limits

**Org boundary:**
- Every server read or write of a job, spec, blob, control or lease checks: worker's org = job's org, and lease holder = this worker.
- A mismatch is `not_owner` or 404, never data.

**Tokens:**
- `dd_wjn_`, `dd_wrk_` and `dd_wjt_` are stored as SHA-256 only, and every mint is audited (A3 pattern).
- Neither side may log the `enrolled`, `rotated`, `offer`, `lease` or `control` frames' `credential` or `job_token` fields.
- Those fields never enter the spool.

**Agent children:**
- They never get the worker credential, a job token, the spool or another job's secrets.
- On top of that: agentadapter `ChildEnv` plus the deny set in §6.6.

**Limits:**
- 1000 frames per minute per socket;
- at most 3 unauthenticated sockets per IP;
- enrolment: 10 per IP per hour;
- upgrades: 30 per credential per minute;
- blob `PUT`s: 600 per job token per hour, plus §7's per-job caps.

**Per-IP rule:** "per IP" uses the trusted-proxy rule (`TRUSTED_PROXY_CIDRS`), so a client can't spoof `X-Forwarded-For`.

**Grep test:** criterion 10's grep covers the spool, `agent.log`, events and the worker's journal after a test-account run.

## 12. Acceptance additions for W2 (from this contract)

1. A `done` sent just before a socket drop is applied after the reconnect (spool replay with a re-attach).
2. A server restart of 90 s mid-job: the job re-attaches and finishes.
3. A socket drop after a `ship` push: the retry returns the stored result, and exactly one PR exists.
4. A rotation with the ack lost and a re-sent rotation: the worker can still authenticate, and the old credential is revoked within 7 days.
5. Path-traversal ids and filenames (`..`, absolute, NUL) are refused on both sides, and nothing is written outside the job dir.
6. A spec asking for a looser sandbox, a higher cap, a disallowed adapter, an `ext::` repo URL, or verify without `allow_verify_commands` is narrowed or refused as in §6.5.
7. An SVG or a mismatched-type blob is rejected 415.

## 13. Decisions at freeze (the maintainers, 2026-11-15)

1. **Adapter order** when the app's agent is empty: each host's `policy.adapters` order, default `claude, grok, codex, antigravity`.
2. **`allow_ship` defaults to `false`** in `policy.toml`: no Create PRs from a Pi until its owner opts in.

## 14. GitHub App repo access (`gittoken.v1`, N6)

Approved 2026-11-17 (`github-app.md` (a control-plane design doc, not published)). This replaces D1/D2 (host `git`/`gh` login) for remote jobs.

**Capability.** The worker lists `gittoken.v1` in `hello.capabilities`, and the server lists it in `hello_ok.capabilities` when the GitHub App is configured.
- The server offers remote jobs only to a worker with it.
- A worker whose server lacks it declines offers with `bad_spec`. The `decline` frame has no detail field, so the reason `server lacks gittoken.v1` goes to the worker's log only.

**Token endpoint.** `POST /worker/v1/jobs/{job_id}/git-token`, with `Authorization: Bearer dd_wjt_…` (the job token, §5.4). The lease must be live and the org must match.

- **Request:** `{"repo":"<repo entry name>","access":"read"|"write"}`.
- **Response 200:** `{"token":"ghs_…","expires_at":"<RFC3339>","url":"https://github.com/<owner>/<repo>"}`, with `Cache-Control: no-store`.
- **Rules:**
  - `repo` must be one of this job's repos, else 403.
  - `write` is allowed only while a `ship` control naming that repo is unanswered for this job, and never for `kind:"test_run"`, else 403.
  - The token is a GitHub App installation token narrowed to that one repo, with `contents: read|write` and `metadata: read`, for about an hour.
  - The server stores nothing.
  - 60 mints per job per hour, else 429.
- **Errors:**
  - 409 `github_app_not_configured`, `github_not_installed` or `repo_not_installed`;
  - 502 `github_unavailable`;
  - 401 when the lease isn't live.
- **Audit:** `git_token.mint` with job, repo and access, never the token.

**Worker rules.**
- **Fetching:** the worker fetches a token right before a remote git command: `read` for clone and fetch, `write` for push. It may reuse a token until 5 minutes before `expires_at`.
- **Where a token may live:** only in memory. It is added to the redactor before first use. It never appears in the spec, `meta.json`, the spool, a `control_result`, an event, a log or `.git/config`.
- **How git gets it:** through per-command `GIT_CONFIG_COUNT`/`GIT_CONFIG_KEY_n`/`GIT_CONFIG_VALUE_n` env, never argv. Three entries:
  - `credential.helper` = empty, which resets host helpers;
  - `http.https://github.com/.extraheader` = empty, which drops any header the host config sets for that origin;
  - `http.https://github.com/.extraheader` = `Authorization: Basic base64(x-access-token:<token>)`.
- **Also set for these commands:** `GIT_TERMINAL_PROMPT=0`, so a refused token fails instead of prompting, and `GIT_ALLOW_PROTOCOL=https`, so a host `url.*.insteadOf` rewrite to ssh or file fails instead of using another credential.
- **Where it runs:** only in the worker's own clone, never with `-C` on an agent-writable worktree, so a rewritten `.git` in the worktree can't redirect the token.
- **What else git loses:** host `GITHUB_TOKEN`, `GH_TOKEN`, `GITHUB_ENTERPRISE_TOKEN`, `GH_ENTERPRISE_TOKEN`, `SSH_AUTH_SOCK`, `SSH_ASKPASS`, `GIT_ASKPASS` and `GIT_CONFIG_PARAMETERS` are removed from these commands' env.
- **Agent children** (agent, reviewer, verify) never receive the token.
- **Errors:** git failure text is redacted before it reaches a `control_result` or the job log. A clone, fetch or push auth failure ends the job, or fails that repo's ship entry, with reason `repo_auth: <repo>`. It is never swallowed.

**Ship result** (`gittoken.v1`):

```json
{"repos":[{"repo":"webapp","branch":"dd/bjob_…/webapp","base":"main","pushed":true,"head_sha":"<40 hex>","error":""}]}
```

The server then opens or updates the PR per repo:
- **Lookup:** `GET /repos/{o}/{r}/pulls?head=<o>:<branch>&base=<base>&state=all`, then `POST /repos/{o}/{r}/pulls` only when there is none.
- **Recording:** the result goes in `job.prs[]` (`kind:"pr"`, `repo`, `branch`, `base`, `url`, `ghNumber`, `ghState`, `status`, `error`), as before.
- **A repo with `pushed:false`** gets no PR call. It is recorded with `status:"skipped"` when its `error` is `no commits ahead of base`, else `status:"failed"` with the worker's (redacted) error, the same words as the local path.

Idempotency stays as in §6.3. A redelivered `ship` is answered from the stored result, and the server's PR lookup prevents a second PR.

**Readiness.** With `gittoken.v1` the worker's `tools` lists `git` only (reasons `missing`, `too_old`). The server still accepts `gh` entries and the reasons `signed_out`/`no_git_helper` from older workers (display only).

## 15. Worker browser (`browser.v1`, worker 0.2.0-rc3)

Additive (worker-browser spec, decisions B1–B8). A remote fix job for a UI defect can take its own after-fix screenshot on a host whose owner allows it.

**Capability.** Every rc3 worker advertises `browser.v1`: it understands the spec fields below. Whether its browser is ready is the `browser` tool, not the capability. The server sends `browser: true` only to workers that advertise `browser.v1` and report `browser` ready.

**Policy block** (hello, status; always present from rc3):

```json
"policy":{…, "allowed_domains":["registry.npmjs.org"], "max_cost_usd":5,
          "browser":"/usr/bin/chromium", "masked_sockets":["/run/example","/run/example.sock"]}
```

- `allowed_domains`: policy `agent_allowed_domains` (`[]` when unset). `max_cost_usd`: policy `max_cost_usd` (0 when unset). Display only: the worker enforces both.
- `browser`: policy `agent_browser`, `""` when unset.
- `masked_sockets`: the last socket scan, at most 128 entries; `[]` without `agent_browser`.
- An invalid policy sends `[]`, 0, `""` and `[]`.

**Tool.** With `agent_browser` set, `tools` carries `{"name":"browser","version":"154.0.8037","ready":true}`. **Only then:** a server before rc3 refuses the name (`ValidateTools`) and closes the socket after 3 bad frames, so the control plane moves to rc3 before any host sets `agent_browser`. Not-ready reasons:
- `missing`: the file is absent, or `<browser> --version` fails or prints no version;
- `unsafe`: no longer a regular executable owned by root and writable only by root;
- `scan_incomplete`: the socket scan hit a bound, so no browser job runs;
- `unsupported_os`: not Linux.

**Socket scan** (B2), at start, every 5 minutes and again when a browser job starts:
- **Roots:** `/run`, `/var/run`, `/tmp`, `/dev/shm`, symlinks resolved, duplicates dropped.
- **Walk:** never follows a symlink, never connects. It skips directories the worker owns that others can't write, and directories it can't enter.
- **Counts:** a unix socket the worker doesn't own and may write (connect needs write). Its directory is masked, or the socket itself when it sits directly in a root. A directory the worker may enter but not list is masked whole, and so is one at depth 6 below a root.
- **Bounds:** more than 20,000 entries in a root, or over 3 s in total, leaves the scan incomplete.
- **Then:** policy `agent_deny_sockets` is added, entries under a masked ancestor are dropped, and a mask that is or contains the worker's state dir is refused (logged).

**Spec fields** (`JobSpec.Project`):

| Field | Rule |
|---|---|
| `browser` | See §6.5. When kept: the agent's sandbox gets unix sockets with every masked socket in `denyRead`; the handoff gets `dd-shot`; the brief, prompt and continue prompt get the screenshot rules. When cleared, the job runs as before. |
| `previewCmd`, `previewUrl` | Both or neither, else `decline bad_spec`. `previewCmd`: at most 512 bytes, one line. `previewUrl`: `http://` with host `127.0.0.1`, `localhost` or `[::1]`, a port, and at most a `/` path. The child gets `DD_PREVIEW_CMD` and `DD_PREVIEW_URL`, never an app secret. Neither empty: the brief says the app has no preview. |
| `agentHosts` | The `agent_allowed_domains` rules, else `decline bad_spec`. Intersected with the policy (§6.5). |

**`dd-shot`** (in the handoff; POSIX sh): `sh dd-shot <DEF-id> <path> [<path>…]`, at most 8 paths, each starting with `/`.
- It runs the preview in the first worktree as its own process group, waits up to 90 s for the URL, and screenshots each path with the browser (`--headless=new --no-sandbox --disable-gpu --disable-dev-shm-usage`, a fresh profile in a short temp dir, 60 s each) into `fix-evidence/<DEF-id>/fix-NN.png`, numbered after the files already there. Then it stops the preview.
- It prints only `DD-SHOT OK <DEF-id> <file> <bytes>B <path>` or `DD-SHOT FAIL <DEF-id> <why>` lines. Exit 0 when every shot was written, 1 otherwise, 2 on bad arguments.
- **NO-SCREENSHOT** on a browser job is meant for a `dd-shot` failure (its `DD-SHOT FAIL` line quoted in `NOTES.md`) or an app with no preview. The loop releases on the marker as for any strict job, and harvest never resolves without a fresh image.

## 16. Verify a submitted ref (`verify_submitted.v1`, worker after 0.2.0-rc4)

Additive (the control plane's bring-your-own-agent spec, decision M5). A user's own agent fixes a defect outside Defect Drainer and submits a branch. A worker verifies it with the same gates as a DD fix (baseline, the app's checks, diff hygiene, the reviewer), with no coding agent, and never pushes.

**Capability.** The worker lists `verify_submitted.v1` in `hello.capabilities`. The server offers a `verify_submitted` job only to such a worker. A worker without it declines the offer `bad_spec` (`spec mode differs from the offer`), as for any mode it doesn't know.

**Offer.** The offer frame's `mode` is `fresh`. The spec's `mode` is `verify_submitted`; that pair is the only one where the two differ.

**Spec** (`kind` must be `batch_fix`), else `decline bad_spec`:

| Field | Rule |
|---|---|
| `mode` | `"verify_submitted"`. |
| `submittedRefs` | `[{"repo": "<repo>", "ref": "<ref>"}]`: exactly one entry per `worktrees[].repo`, no other repo. `ref` is a branch name or a 40- or 64-hex commit id, with the base-branch rules: `[A-Za-z0-9._/-]{1,200}`, not starting with `-`, no `..`, `//`, trailing `/` or `.lock`. Any other mode carries no `submittedRefs`. |
| `worktrees[].branch` | `""`: the worktrees are detached. A `dd/…` branch is refused. |
| `diffBase`, `baseline`, `priorAgentRun`, `resumeSession` | Absent: the worker measures them. |
| `baselineWorktrees` | Never sent by a server, in any mode. Derived by the worker (§8.2 style): detached worktrees at each base, `{state}/jobs/<job_id>/baseline-worktrees/<repo>`. |
| `app.browser` | Ignored: no screenshots are taken. Fix evidence comes from the server. |

**Setup**, per repo, before any check:
1. The base is fetched and `BaseRef` resolved as for any remote job (§8.3, §14).
2. The submitted ref is fetched with the job's **read** token (`git fetch --no-tags origin -- <ref>`) and pinned to the commit it names. A ref the remote lacks, or a commit-id ref that resolves to another commit, fails the job `submitted_ref_missing: <repo> <ref>`. An auth refusal is `repo_auth`.
3. A detached worktree is cut at that commit (`worktrees/<repo>`), and another at `BaseRef` (`baseline-worktrees/<repo>`).
4. The diff base is the merge-base of the commit and `BaseRef`. If there is none, the job fails `no_merge_base: <repo> <ref>`.

A failure at any step ends the run `done {state:"failed", line:"<reason>: …"}` before the baseline. No token with write access is asked for.

**Run.**
- **No coding agent:** no prompt is built and no implementer starts. There is no `agent_run` event. The reviewer is the only agent spend, with the job's `adapter` and `model`.
- **Events, in order:**
  - `status` phases `handoff`, `prepared`, `ready` (the adapter's login is checked, for the reviewer);
  - `baseline`, from the base worktrees;
  - `status running` with `diffBase` (the merge-bases) and **`submittedHeads`** (`{"<repo>": "<commit verified>"}`), so the server can tell whether the branch moved before it opens a PR;
  - `status loop_ended`, then `status agent_exit` with `failed` false;
  - `verification` (with `diffHygiene` from the merge-base to the commit), `review` and `harvest`, as for a batch fix;
  - `done {state:"completed", line:"verify complete — submitted refs checked; nothing pushed"}`, then `status exited`.
- **Verdict:** the rules are unchanged (§8 item 8). `harvest.defects` carries no worker images; the server applies its own evidence rule.

**After the run.** The job never ships, resumes or reruns. `ship` and `resume` controls fail `bad_spec`, and a rerun offer is declined `bad_spec`. `diff`, `ship_preview` and `discard` work as usual; `discard` also removes the base worktrees.

## 17. Job stack (`job_stack.v1`, worker 0.2.0-rc6)

Additive (the control plane's job-stack spec, decisions S1–S9). An app defines its job stack once: up to 4 services and an optional throwaway Postgres. A browser job (§15) boots it inside the agent's sandbox with the `dd-stack` helper, for the agent to try the app and for `dd-shot`'s after-fix screenshot.

**Capability.** Every rc6 worker advertises `job_stack.v1`: it understands the spec fields below. Whether Postgres is ready is the `postgres` tool. The server sends services only to workers that advertise the capability; one whose services need Postgres goes only to a worker whose policy block has `postgres` set and whose `postgres` tool is ready. An older worker would ignore the fields, so it must not be offered such a job.

**Policy block** (hello, status): `"postgres": "/usr/lib/postgresql/15/bin"`, policy `agent_postgres`. Omitted when unset or when the policy is invalid.

**Tool.** With `agent_postgres` set, `tools` carries `{"name":"postgres","version":"15.10","ready":true}` (the version from `<dir>/postgres --version`). **Only then:** a server before rc6 refuses the name (`ValidateTools`), so the control plane moves to rc6 before any host sets `agent_postgres`. Not-ready reasons:
- `missing`: the directory or one of `initdb`, `pg_ctl`, `postgres` is absent, or `--version` fails or prints no version;
- `unsafe`: the directory or a binary is no longer root's alone;
- `unsupported_os`: not Linux.

**Spec fields** (`JobSpec.Project`), else `decline bad_spec`:

| Field | Rule |
|---|---|
| `jobStack` | At most 4, in start order. Each: `name` `[a-z][a-z0-9-]{0,31}`, unique; `repo` one of the job's `worktrees[].repo`; `install`, `migrate` (optional), `seed` (at most 4, none blank) and `start` (required), each one line of at most 500 bytes; `port` 1024–65535, unique, not the `previewUrl` port; `health` a path starting with `/` (`[A-Za-z0-9/._~%?=&-]`, at most 200 bytes); `env` (below); `needsPostgres`. |
| `env`, `previewEnv` | At most 32 entries. Names pass `ValidEnvName`; values are one line of at most 1024 bytes. Any `{token}` of letters, digits and `._:-` must be `{random}`, `{services.<name>.url}` of a listed service, `{postgres.url}` when a service has `needsPostgres`, or `{signin.url}`, `{signin.email}`, `{signin.password}` with a `jobStackSignIn`; anything else, such as `{secret:NAME}`, is refused. |
| `previewTimeoutSec` | 0 (meaning 90) or 30–300. The whole stack's bound and `dd-shot`'s wait for the preview URL. |
| `jobStackSignIn` | Optional Stack sign-in (S10): `{url, email, password, method, form, http, successPath}`. Needs `jobStack` and `previewUrl`. `url` and `successPath` follow the `health` path rule. `email`: one line, 1–254 bytes. `password`: one line, 8–256 bytes (the app's seed user, never a real credential). `method` `"form"` needs `form: {emailSelector, passwordSelector, submitSelector}` (CSS, one line, at most 200 bytes each) and no `http`; `"http"` needs `http: {method, path, bodyTemplate}` (`POST`, `PUT` or `PATCH`; `path` as `url`; a JSON body of at most 2048 bytes using `{random}`, `{services.<name>.url}` and `{signin.*}` only) and no `form`. |
| `jobStackSignIn.password` = `"{random}"` | Additive, `signin_random.v1` (worker 0.2.0-rc7): exactly this value means a password **generated per job run**. The worker fills it with the run's `{random}` value (64 hex characters) in `{signin.password}`, `DD_SIGNIN_PASSWORD` and `dd-shot`'s sign-in, so a seed step that reads `{signin.password}` and the sign-in agree, and nobody types or sees it. Any other text, braces included, is a literal password under the rule above. The worker lists `signin_random.v1` in `hello.capabilities`; the server offers such a job only to a worker that lists it. |

`previewEnv` and `previewTimeoutSec` are checked without services too, and then ignored: a job without services runs as before, `dd-shot` byte for byte.

**Placeholders.** `{services.<name>.url}` is `http://127.0.0.1:<port>`. `{postgres.url}` is `postgresql://postgres@127.0.0.1:<port>/postgres` on a free loopback port. `{random}` is 32 random bytes in hex, one value per job run, the same in every entry, so a service and the preview can share it. `{signin.url}` is the app URL's origin plus `jobStackSignIn.url`; `{signin.email}` and `{signin.password}` are the seed user's. The worker removes the `{random}` value and the sign-in password from every event it sends (log lines, notes, diff hygiene, review and verification text) and from `agent.log`, as `[redacted]`, and from the `diff` control's result.

**Diff check** (S10). After the agent, a worktree diff (added lines, or an untracked file) that holds the password or the `{random}` value sets `diffHygiene.stackSecret: true` with a job-log warning, and the run's `harvest.allowResolve` is false. A `ship` control whose diff adds the password is refused `policy_denied`; for a generated password (`"{random}"`) that is the `{random}` value of any of the job's runs. From 0.2.0-rc7 the worker records each run's `{random}` value (and a typed password) in the job's state dir, outside the handoff, so the `diff` and `ship` controls after the run, also after a restart, still remove and refuse them. A value already at the base (an app's own seed file) doesn't count.

**`dd-stack`** (in the handoff next to `dd-shot`; POSIX sh): `sh dd-stack run -- <cmd> [<arg>…]`, in one sandboxed call.
1. If a service needs Postgres: `initdb` in a fresh directory under `$TMPDIR`, trust auth, then `pg_ctl start` on a random loopback port (no unix socket).
2. Each service in order, in its worktree with its env: `install`, `migrate`, each seed, then `start` as its own process group, waiting up to 120 s for `http://127.0.0.1:<port><health>` to answer 2xx. The whole stack must be up within `previewTimeoutSec`.
3. `<cmd>` runs with `previewEnv`, not the services' env.
4. Everything stops on any exit, Postgres included, and the temp directory is removed.

With a `jobStackSignIn` it also exports `DD_SIGNIN_URL`, `DD_SIGNIN_EMAIL` and `DD_SIGNIN_PASSWORD` to every service step and to `<cmd>`.

It prints only these lines, never an env value: `DD-STACK UP postgres 127.0.0.1:<port>`, `DD-STACK OK <service> <step> <secs>s`, `DD-STACK UP <service> http://127.0.0.1:<port>`, `DD-STACK RUN`, `DD-STACK FAIL <service> <step> log=.dd-stack/<file>` followed by that log's last 20 lines, and `DD-STACK DOWN`. Steps are `install`, `migrate`, `seed-<n>`, `start`, `health` (and `initdb`, `start` for `postgres`). Exit: `<cmd>`'s status once the stack is up, 125 when the stack failed, 2 on bad arguments. Logs stay in `.dd-stack/` in the handoff.

**`dd-shot`** with services: the preview runs as `dd-stack run -- sh -c <previewCmd>`, and `dd-shot` waits `previewTimeoutSec` for the URL instead of 90 s. A failed stack prints `DD-SHOT FAIL <DEF-id> stack <service> <step> log=.dd-stack/<file>` and that log's last 20 lines. Arguments, output and exit codes are otherwise §15's.

**Stack sign-in in `dd-shot`** (S10). Once the app answers, `dd-shot` runs the worker's own binary, `dd-worker shot` (a DevTools-protocol client built into the worker; nothing is installed at run time), with the sign-in rendered into `dd-shot-signin.json` (mode 0600) in the handoff. It starts the host browser headless with a DevTools port on loopback, then:
- **form:** opens `{signin.url}`, waits up to 15 s for the three selectors, sets the email and password the way typing would (the native value setter, then `input` and `change` events), clicks submit and waits up to 15 s to leave the sign-in page;
- **http:** opens `{signin.url}` and calls `fetch(path, {method, body, credentials: "include"})` from that page, so the session cookie lands in the browser; it needs a 2xx;
- **success check,** when `successPath` is set: the path must load as itself (not redirected) with a status below 400.

It prints `DD-SHOT SIGNIN OK <form|http>`, then takes each screenshot at 1280×800 after the page's network settles, with §15's lines. A failed sign-in prints `DD-SHOT FAIL <DEF-id> signin <reason>` (`no-field <email|password|submit>`, `still-on-signin`, `http <status>`, `redirected <path>`, `open …`, `browser …`), takes no screenshot and exits 1. Neither prints a credential.

**Brief.** A `## Stack` section lists each service's name, repo, steps, URL and health path, and Postgres when used (never an env value), with how to run `dd-stack` and the rule that setup files never go in a worktree. With a Stack sign-in it names the test user's email and the `DD_SIGNIN_*` env, never the password, and the Screenshots section says `dd-shot` signs in first.

## 18. Project keys (`project_keys.v1`, worker 0.2.0-rc7)

Additive. What Defect Drainer called an **app** (a group of repos with its defects and settings) is now a **project**. Only key names change: values, ids and behaviour stay as they are. `JobSpec.Project` was `JobSpec.App` before rc7.

| Where | Key from rc7 | Deprecated alias (until 1.0) |
|---|---|---|
| `JobSpec` | `projectId` | `appId` |
| `JobSpec` | `project` (the settings object, same fields) | `app` |
| `Defect`, `Batch`, `TestRun` | `project_id` | `app_id` |

- **Capability.** The worker lists `project_keys.v1` in `hello.capabilities`. The server sends the old keys **only** to a worker that does not list it, so a worker before rc7 keeps working unchanged.
- **Decoding.** A worker with `project_keys.v1` reads the new keys. When a new key is absent (for an id, also when it is empty; for `project`, also when it is `null`), it reads the old one. A spec that carries a key and its alias with different values, anywhere in it, is declined `bad_spec`; the worker logs `conflicting keys: <key> and <alias> differ`. The same values under both keys are accepted.
- **Encoding.** Everything the worker writes (its job record on disk) uses the new keys only. A job record written by an older worker still reads.
- **Text.** The brief's `## Project` section, `- Project:` in a test brief, the `(Project settings)` labels and the `project <id> …` log line replace their "App" forms.
- **Not changed:** paths stay keyed by job id, redaction is the same, and the worker never reads an id's prefix.
- **1.0** removes the aliases: the server sends and the worker reads the new keys only.

## 19. Sandboxed verify (`verify_sandbox.v1`, worker 0.2.0-rc9)

Additive. A project's verify commands run on the worker inside a sandbox, so a host can run them by default and a fix from outside Defect Drainer can be verified there. The host setup guide describes the layout for host owners.

- **Policy.** `verify_commands = "sandbox" | "off"`, default `"sandbox"`. There is no unsandboxed value: the worker has no code path that runs a verify command outside the sandbox. `allow_verify_commands` is read until 1.0: when the file has no `verify_commands`, an explicit false means `"off"` (a host owner's no stays a no) and true means `"sandbox"`; `dd-worker policy check` prints `verify=sandbox|off` and, when the file sets it, `deprecated: allow_verify_commands`.
- **Capability.** At start and in the readiness loop (§4.2) the worker runs a self-test: bwrap starts with a hidden dir, a read-only bind and a writable dir, and the hidden file must be gone, the read-only dir must refuse a write and the writable one must take it; the in-sandbox bridge reaches the egress proxy, a `CONNECT` to an allowed name is tunnelled and one to another name gets 403, with a fake target in the worker (no network). The hello lists `verify_sandbox.v1` only while it passes, and its `verify_sandbox` field gives the same result with a reason, for example `{"ready": false, "reason": "bwrap: not found"}` (reason tokens: `bwrap`, `socat`, `egress`, `self-test`). Both are set when the worker says hello; a host that gains a working sandbox later advertises it after a restart. `dd-worker status` prints `verify sandbox: ready` or `verify sandbox: unavailable (<reason>)`.
- **Scheduling.** A server offers a job whose project has verify commands only to a worker that lists `verify_sandbox.v1` and whose `policy.verify_commands` is not `"off"`. The worker still decides on its own: at offer, `"off"` sets `verifySkipped: "host policy"` and a failed self-test sets `verifySkipped: "verify_sandbox_unavailable"`; the job runs, records `verification {ran:false, skippedReason}` and resolves nothing. If the sandbox can't start at run time, the run is skipped the same way: a layout the worker refuses (below), or a sandbox that never reached the command (bwrap or the bridge failed; the wrapper says `ready` on a pipe just before it runs the command). Such a failure is never recorded as the check failing.
- **Layout.** `bwrap --unshare-all --unshare-net --die-with-parent --new-session --cap-drop ALL` (plus `--unshare-user --disable-userns` where bwrap has it) `--ro-bind / / --proc /proc --dev /dev`, then a tmpfs (`--size` 64 MiB where bwrap has it) over the worker's config and state dirs, the systemd credential dir, the agent's deny-read paths, a browser job's masked sockets, `$HOME`, `/tmp`, `/run` and `/var/run` (a file is covered with `/dev/null`); the job's worktrees and a per-run `TMPDIR` and cache dir, made fresh by the worker in the job's dir (never in the agent-writable handoff), bound writable; each worktree's `.git` entry (it must be a regular file) and its clone's git dir bound read-only; the proxy's socket dir bound read-only at `/run/dd-verify`. Every bound path must lie in the job's dir or the clones dir, with no symlink at or below that root, and must not be or hold a hidden path; otherwise the run is skipped (`verify_sandbox_unavailable`) and nothing is mounted. The command runs as `sh -c <command>` in its worktree, with the same 20-minute timeout per command, and with `ulimit` 8192 open files, 2048 processes and 8 GiB per file. A timeout or cancel kills the sandbox, whose PID namespace takes every process the command started.
- **Environment.** Built, not inherited: `PATH` (the host's, or the job toolchain's), `HOME`, `TMPDIR`, `LANG`, `CI=1`, `HTTPS_PROXY`, `HTTP_PROXY` and their lowercase forms, and the npm, Go, pip, pub, cargo and XDG cache variables. Never a `secrets.env` value, an adapter key or the test-account password.
- **Network.** The sandbox has none. A `socat` bridge inside listens on `127.0.0.1:18080` and forwards to the worker's per-run proxy on a Unix socket. The proxy allows exact host names: `policy.agent_allowed_domains` narrowed by `AppSettings.agentHosts` (§6.5, the agent's list). A `CONNECT` to an allowed name on port 443 or 80 is tunnelled, a plain-HTTP request in absolute form to one on port 80 is forwarded, and anything else (another name, another port, an IP address, a request without a host) gets 403 and a job-log line `verify: egress refused <host>`: once per host and at most 20 hosts a run, the host name only, lowercased, cut to 253 bytes, with any other character as `_`. The proxy never dials loopback, link-local, private (RFC 1918, ULA), carrier-grade NAT (`100.64.0.0/10`), `0.0.0.0/8`, multicast or unspecified addresses, so an allowed name can't reach the host's own services or its LAN. It serves at most 48 connections at once, closes a tunnel idle for 2 minutes and an idle client connection after 60 seconds.
- **Not in v1.** Services: verify gets no job stack. The control plane's local runner runs verify unsandboxed (development only), and only because its `exec.Host` sets `UnsandboxedVerify`; a host with neither a verify sandbox nor that opt-in skips the checks with `verify_sandbox_unavailable`.

## 20. Per-job limits (`job_limits.v1`, worker 0.2.0-rc10)

Additive. The worker runs each run of a job in its own cgroup v2, under the systemd unit's delegated cgroup, with memory, task and CPU limits from host policy (`job_memory_max`, `job_tasks_max`, `job_cpu_percent`; defaults in the host setup guide). The implementer, the reviewers and the verify sandbox start in it (`CLONE_INTO_CGROUP`), so everything they start counts against it; when the run ends, what is left is killed and the cgroup removed.

- **Capability.** The hello lists `job_limits.v1` only while the limits are enforced, and `job_limits` gives the same state with the numbers or a reason (§8, item 14). A job spec carries no limit: nothing a server sends can raise or lower them.
- **Declines.** A host whose policy sets a `job_*` key declines every offer `policy_denied` while a limit it names can't be enforced (no delegated cgroup, or the controller for that limit missing). A host whose policy sets none runs jobs without the limits it can't set, and says so in `job_limits` and `dd-worker status`.
- **Job log.** The first lines of a run name its limits (`job limits: memory 3 GiB, 4096 tasks`); a run whose processes reached the memory limit gets a `warn` line before `done` saying how many the kernel killed.

## 21. Job messages (`job_messages.v1`, worker 0.2.0-rc10)

Additive. People, through the console or MCP, talk with the coding agent working a job, in both directions, and a finished batch fix answers questions in a read-only chat run. The product spec is the control plane's `docs/job-messages.md`.

- **Capability.** The worker lists `job_messages.v1`. A server sends none of the frames or fields below to a worker that does not list it, and answers a person's message on such a job with a refusal.
- **Spec.** `JobSpec.messaging` turns messages on for a run: `{autonomy: "autonomous"|"interactive", askTimeoutSec, maxQuestions, askedSoFar}`. Absent, a run is exactly as before. With it the worker writes `MESSAGES.md` into the handoff (how to read the inbox and write the outbox, and, for an interactive job, how to ask) and adds one line naming it to every prompt.
- **Inbox.** Controls `message` and `interrupt` carry `control.messages`: at most 10 `{id, author, text, links:[{url, title}], images:[{sha256, mime, size} | {url}], at}`. Images are blobs the worker GETs from the job's blob endpoint (§7), never inline data; a `url` image is listed and never fetched. The worker answers `{}` once it holds them, or fails with code `internal` and detail `job is not running` when the job has no live run, so the server can answer them with a chat run. The run takes held messages at its next turn boundary: after an agent iteration whose stop was the agent's own (artifacts complete, blocked, no progress, or none), it writes `INBOX.md` (each message quoted, images under `inbox/`) and resumes the same session with a prompt that points at it, then sends `delivered {ids}`. A cap or a failure ends the job instead, and its held messages are dropped; the server keeps them queued. A new run starts with an empty inbox.
- **Interrupt.** `interrupt` also stops the implementer at once (SIGINT, SIGKILL after the cancel grace); a reviewer or verify step is never interrupted. The stopped iteration is not a failure, and `delivered` carries `interrupted: true`.
- **Outbox.** The agent appends `{text, links, images:[path], ask}` lines to `OUTBOX.jsonl`. After each iteration the worker reads complete new lines (at most 20 per iteration, a 4 MiB file) and sends one `message` event per line: `text` (at most 8000 characters), http(s) `links` (at most 10), and `images` (paths under the handoff or a worktree, regular files, no symlink, PNG, JPEG, WebP or GIF, at most 1 MiB, at most 4) uploaded as blobs before the event, like harvested images. What was left out is listed in `dropped`. A Resume or Re-run starts past the lines an earlier run wrote.
- **Asking.** In an interactive job, a line with `ask: true` makes the worker wait instead of starting the next iteration: `waiting {until}`, then `waiting {answered: true}` when a message arrives, or `waiting {timedOut: true}` and `delivered {timedOut: true}` after `askTimeoutSec` (default 1800, at most 86400), when the agent is told to go on. Waiting time does not count toward `agentMaxWallSec`. With `maxQuestions` set, an ask past it is a plain message. In an autonomous job an ask is a plain message.
- **Chat runs.** A `resume` control whose spec has `mode: "chat"` and `chat: {messages, maxTurns, maxWallSec, maxCostUsd}` is a chat run on a finished batch fix. It needs the job's worktrees on the worker (else `bad_spec`, `worktrees discarded: <repo>`) and `priorAgentRun.sessionId`. It reuses the fix run's worktree bindings and diff base as the worker stored them (no base fetch), and the worker keeps the fix's spec as the job's, so `diff`, `ship_preview`, `ship` and a later Resume are unchanged by it. It runs no baseline, verify, review, harvest or ship: it writes `INBOX.md` and resumes the session as `agentadapter.Chat`, which for Claude is `--disallowedTools Bash,Edit,Write,NotebookEdit,Task,MultiEdit --resume <id>` with a settings file that allows reads only; other adapters refuse it. It sends `delivered`, a `message {chat: true, replyTo}` with the answer, a `chat` event whose `chatRun` is `{turns, costUsd, costByModel, sessionId, answered, error, changed, overBudget}` and `done {state: "chat"}`. `changed` means the worktrees differ after the run (HEAD, status or a changed file), which a read-only run must never cause. The chat agent starts in the run's cgroup (§20) like the implementer. Defaults: 20 turns, 600 s. If the worker restarts during a chat run, recovery (§6.4) cannot tell it from a fix run and appends `done {state: "failed", line: "worker_restarted: agent child lost"}`; a server that sent the chat treats that done as the end of the chat, not as the job's new status, and the job keeps the fix's result.
- **Not in v1.** Delivery mid-turn without stopping the agent (Claude's stream-json input), and messages to test-run jobs from the console.


## 22. No visual change (worker 0.2.0-rc10)

Additive. A headless fix with nothing visible to show (an API guard, a log line, a backend rule) can claim so instead of attaching an after-fix image, like the control plane's MCP `submit_fix` `no_visual_change`. No capability: a worker that doesn't know the marker never sends the field, and a server that doesn't read it resolves nothing without an image, as before.

- **Marker.** A full line `NO-VISUAL: <DEF-id>` in `NOTES.md`, matched exactly like `UNFIXED`. The reason is the next non-blank line, kept on one line and cut to 500 bytes. A marker with no reason, or whose next line starts another marker, claims nothing.
- **Loop.** A claimed defect with its fix notes counts as complete in any sandbox, in place of the image.
- **Harvest.** `HarvestedDefect.noVisual` carries the reason, redacted against the host's secret values like the note. `UNFIXED` wins: a defect `NOTES.md` declines carries no `noVisual`, even with a `NO-VISUAL` marker.
- **Review.** `REVIEW.md` tells every lens that the claim takes the place of an image, and that a defect or change that shows in the UI, or a fix no test in the diff proves, is a `high` finding for that defect.
- **Server.** A server may resolve a claimed defect with no new image only when the run may resolve, verification passed, and a required review ran and passed. It records the claim with the resolution.

## 23. Self-update (`self_update.v1`, worker 0.2.0-rc10)

Additive. A host that opts in updates dd-worker to the server's target release by itself. The design record, threat model and alternatives are `docs/adr/0002-self-update.md`; the host owner's side is the host setup guide, Self-update.

- **Capability.** Every rc10 worker lists `self_update.v1`, whatever its policy says.
- **`hello_ok.target_release`** (string, optional): the version the server wants its workers on (`DEFECT_DRAINER_WORKER_RELEASE`, without a `v`). Sent only to a worker that lists `self_update.v1`. It names a version only: the worker downloads from a URL compiled into it, never one from the server, and a target is only a request. No new frame: a server that changes its target restarts, and the reconnect's `hello_ok` carries the new one.
- **`hello.self_update` and `status.self_update`** (object, optional, display only): `{"mode": "off"|"server", "state": "idle"|"draining"|"updating"|"cooldown", "target", "reason", "last": {"from", "to", "result", "reason", "at"}}`. `target` is the target as the worker last saw it; `reason` says why an idle or cooling-down worker is not updating (for example `off`, `not_newer`, `cross_minor`, `outside_window`, `no_root_step`); `last` is the host's last update (`result` `succeeded`, `rolled_back`, `refused` or `failed`, `at` RFC 3339), omitted before the first. The worker sends a `status` frame whenever the state, reason or last result changes.
- **Host rules.** Only with policy `auto_update = "server"` (default `"off"`), only to a newer version in the same major and minor (`rcN` compares by N: `0.2.0-rc9 < 0.2.0-rc10 < 0.2.0`), only inside `auto_update_window` when set, and only a release whose `SHA256SUMS` carries an Ed25519 signature (`SHA256SUMS.sig`) by a release key compiled into the running binary. A root step on the host re-checks every rule; the worker checks them only to avoid a pointless request.
- **Draining.** While waiting for its jobs to end before an update, the worker declines new offers `busy` (detail `updating dd-worker`), so the server sends them elsewhere. No new decline reason. The update restarts the worker, which reconnects with the new version in its `hello`.
- **Not in v1.** A server-pushed update frame, downloads from anywhere but the project's GitHub releases, and updates across a minor version.

## 24. Eval jobs (`eval.v1`, worker 0.2.0-rc11)

Additive. An eval job measures whether an agent skill changes what an agent does: it runs a suite's tasks with Claude Code, once with the skill installed and once without (the `none` baseline), several times each, grades each run's final workspace, and reports one record per run. The suite format is Skill Forge's (`evals/<artifact>/suite.json`, schema 1).

- **Capability.** The worker lists `eval.v1` in `hello.capabilities`. The server offers an `eval` job only to such a worker. A worker without it declines `bad_spec` (`unknown kind "eval"`).
- **Policy.** `allow_eval = true` (default `false`; a worker before 0.2.0-rc11 reports the key as `unknown_key`), reported as `policy.allow_eval` in `hello` and `status` (omitted when false). A worker whose policy leaves it off declines `policy_denied` (detail `eval jobs are off (policy)`). An eval job needs the `claude` adapter in API-key mode, since each run starts from an empty Claude configuration; otherwise it declines `policy_denied` (detail `eval needs claude with an API key`). The key is the host's (`secrets.env`), as for every other job.
- **Offer and spec.** Offer and spec `mode` are `fresh`; an eval job never reruns, resumes, chats or ships (those offers and controls fail `bad_spec`). The spec has `kind: "eval"`, a `model` (required: the judge and every run use it), exactly one detached worktree (`branch: ""`, `baseBranch` the ref to read: a branch or a commit id, the base-branch rules), no defects, verify commands or job stack, and:

| Field | Rule |
|---|---|
| `eval.suite` | Path of the suite file in the repo, relative, clean, ending in `.json`. |
| `eval.artifact` | Path of the skill directory in the repo (it holds `SKILL.md`), relative and clean. |
| `eval.name` | The skill's name: `[a-z0-9][a-z0-9-]{0,63}`. It is installed as `skills/<name>/` in the run's configuration. |
| `eval.maxCostUsd` | The job's total budget, 1 to 100. |
| `eval.judgePrice` | `{"inputPerMTokUsd", "outputPerMTokUsd"}`, both > 0 and at most 1000: the model's price, from the server's price table, for the judge's cost. |

- **Suite checks** (after the worktree is cut). The suite file is at most 256 KiB, `schema` 1, 1 to 20 `tasks` with unique ids (`[a-z0-9][a-z0-9-]{0,63}`), `repeats` 1 to 5, `caps.turns` 1 to 100, `caps.wall_sec` 30 to 3600, `caps.cost_usd` above 0 and at most 10, `network` empty (v1 runs every agent without network), each `fixture` a relative directory under the suite's directory, each `prompt` 1 to 8 KiB, 1 to 10 assertions per task with at most one `llm-rubric`. Assertion types: `command` (`run`, `expect_exit`, default 0), `diff-files-max` (`value`, a whole number), `regex-present` and `regex-absent` (`file`, relative; `value`, an RE2 pattern), `llm-rubric` (`value`, the rubric, at most 4 KiB). Any other shape fails the job `bad_suite: <what>`. The suite's `model` is ignored. Baselines: `none` runs; `previous` is skipped in v1 with a log line.
- **Runs.** For each repeat, each task, each configuration (`candidate`, `none`; their order alternates by repeat): a fresh run directory in the job's dir with the fixture copied to `ws/` and an empty Claude configuration (for `candidate`, the artifact directory copied into `skills/<name>/`). Claude Code runs the task's `prompt` headless in `ws/` with the implementer sandbox (writes to `ws/` only, no network), `--max-turns caps.turns`, `--max-budget-usd` the smaller of `caps.cost_usd` and what is left of the budget, and `caps.wall_sec` as its wall limit.
- **Budget.** Spend is each run's agent cost (from the CLI's result) plus the judge's (from the API's `usage` and `judgePrice`). A run starts only while at least `caps.cost_usd` is left; otherwise the job stops with `stoppedBy: "cost_cap"`. The judge is asked only while at least $0.05 is left; otherwise that assertion is `error: "budget"`.
- **Grading** (out of the agent's reach, after it exits). `command` runs `sh -c <run>` in `ws/` in the verify sandbox (§19: no network, no secrets, 20 minutes), whatever the host's `verify_commands`; without a working sandbox the assertion is `error: "verify_sandbox_unavailable"`. `diff-files-max` counts files added, removed or changed in `ws/` against the fixture, leaving out the agent's cache dir `ws/.cache`. `regex-*` read one file of `ws/` (at most 1 MiB; missing counts as no match). `llm-rubric` is one call from the worker to the model API with the host key: the rubric, the agent's final reply (at most 8 KiB) and the changed files (at most 32 KiB), answered as `{"pass": bool, "reason": string}`. A run passes when every assertion passes.
- **Events.** `status` phases `handoff`, `prepared`, `ready`, `running`; then one `eval` event per run, `{"kind": "eval", "eval": {"record": {...}}}`, and a final one with `{"summary": {...}}`; then `done {state: "completed", line: "eval: <n> of <total> runs, $<cost>"}` (also when the budget stopped it) and `status exited`. A failure before the first run is `done {state: "failed", line: "<reason>: …"}`.
  - **record:** `n` (1-based), `task`, `config` (`candidate` or `none`), `repeat`, `passed`, `asserts` (`[{"type", "pass", "error"?, "reason"?}]`, reasons at most 300 bytes), `turns`, `costUsd`, `judgeCostUsd`, `wallMs`, `inputTokens`, `outputTokens`, `error`? (why the agent run failed: `wall`, `agent_auth: …`, the CLI's error).
  - **summary:** `runs`, `total`, `costUsd`, `stoppedBy` (`""`, `cost_cap` or `cancelled`), `skipped` (`["previous"]` in v1), and `tasks`: `[{"task", "config", "runs", "passed"}]`.
- **Not kept.** Transcripts and workspaces stay in the job's dir on the worker and go with it. No blob is uploaded. The key never enters a run directory, a configuration, the verify sandbox, a record or a log line; the judge's reason is redacted like any other text.
- **Not in v1.** The `previous` baseline, suite network hosts, a per-tenant key from the server, and grading with Promptfoo.
