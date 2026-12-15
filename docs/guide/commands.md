# Commands

This page documents the CLI surface implemented in this repository.

Global flags:

```sh
--root string       ANGEE_ROOT containing angee.yaml (default: auto-discover)
--operator string   operator URL for HTTP mode
--json              write JSON output
--verbose, -v       increase diagnostic verbosity (repeat as -vv)
--version           print the Angee CLI version
```

`-v` reports active phases and emits periodic heartbeats for slow steps. `-vv`
also traces every subprocess and HTTP call, including its duration. Set
`ANGEE_VERBOSE=0`, `1`, or `2` for the corresponding default, where `0` is the
normal warning-only output, `1` is `-v`, and `2` is `-vv`; an explicitly passed
`--verbose` flag wins over the environment variable.

`-v` no longer prints the version. Use `angee version` or `angee --version`
instead. The version command supports the global JSON mode:

```sh
angee version
angee --json version
```

If a command seems slow or stuck, rerun it with `-v`. Angee names each phase as
it starts and prints a heartbeat every few seconds while a phase is still
running, so you can distinguish slow work from a stalled command; use `-vv` to
identify the specific subprocess or HTTP request.

`-vv` output includes up to 4 KiB of what each subprocess printed. Resolved
secret values and credential-bearing URLs are masked before anything is
written, and control characters are escaped, but review the output before
sharing it, since a tool may print other data you consider sensitive.

## Environment variables

| Variable | Default | Purpose |
|---|---:|---|
| `ANGEE_VERBOSE` | `0` | Default diagnostic verbosity: `0` is warnings only, `1` names phases, and `2` traces commands and requests. |
| `ANGEE_ACCESSIBLE` | unset | Set to `1` to use scripted line prompts for template inputs instead of the interactive form. |
| `ANGEE_GIT_TIMEOUT` | `2m` | Deadline for network git clone, fetch, pull, and push operations. Accepts a Go duration; `0` disables the deadline. |
| `ANGEE_JOB_TIMEOUT` | `30m` | Deadline for a job run, including the downstream jobs and service restarts of `--chained-restart`. Also bounds how long `angee dev -d` waits for the stack's jobs to finish. Accepts a Go duration; `0` disables the deadline. A run that hits it is recorded as failed and releases the stack for other lifecycle changes. |
| `ANGEE_LOCK_TIMEOUT` | `0` | Maximum wait for `run/operator.lock`, and for the `.<name>.angee.lock` beside a git source's cache. Accepts a Go duration; `0` keeps waiting until the caller is cancelled. |
| `ANGEE_OPERATOR_TIMEOUT` | `30m` | Deadline for non-streaming requests to a remote operator. Accepts a Go duration; `0` disables the deadline. Streaming requests are not given this timeout. |

Without `--root`, the CLI walks upward from the current directory, preferring
`angee.yaml`, then `.angee/angee.yaml`. In dev checkouts that expose workspace
templates at `templates/workspaces` or legacy `.templates/workspaces`, it uses
`.angee` so workspace state stays out of the source root.

## Stack

```sh
angee doctor
angee init [path] [--template <ref>] [--repository <repo>[@<ref>] ...] [--extra-source <repo>[@<ref>] ...] [--answers <file> ...] [--input key=value ...] [--yes] [--force]
angee stack init <template> [path] [--repository <repo>[@<ref>] ...] [--extra-source <repo>[@<ref>] ...] [--answers <file> ...] [--input key=value ...] [--yes] [--force]
angee stack update [--template [-i] [--repository <repo>[@<ref>] ...] [--extra-source <repo>[@<ref>] ...] [--answers <file> ...] [--input key=value ...] [--skip <path-or-pattern> ...]] [--dry-run] [--overwrite]
angee stack destroy [--purge]
angee status
```

`angee status` prints each declared count with what the runtime reports, for
example `services: 8 (5 running, 3 skipped)` and
`jobs: 4 (2 completed, 1 failed, 1 skipped)`. Failed means exited non-zero or
could not start; a service stopped by `angee stop` or Ctrl-C is not failed.
Skipped means the runtime did not run it because a dependency failed. `--json`
carries the same counts under `summary`.

Each failed service gets a line under the counts with its exit status, or the
reason it failed:

```text
services: 14 (13 running, 1 failed)
  celery-worker	failed (exit 1)
```

A service the runtime is restarting after it exited (its restart policy, see
the manifest guide) is counted as `restarting` and gets a line too, such as
`celery-worker	restarting (exit 1, 3 restarts)`.

In `--json`, each service keeps the runtime's own `status` (process-compose
reports an exited process as `Completed` whatever its exit status) and adds
`outcome` (the verdict the counts use: `running`, `completed`, `failed`,
`restarting`, `stopped`, `skipped`, `pending`, `never-run` or `unknown`),
`exit_code` and, for a local service, `restarts`.

A local service killed by a signal reads as stopped, not failed.
process-compose reports exit code `-1` for any signal: a crash such as a
segmentation fault, a `SIGKILL` from the OOM killer and `angee stop` look the
same. A container's exit code keeps the signal (`137` for `SIGKILL`), but `137`
and `143` also read as stopped, since `angee stop` and `angee down` end
containers with them.

`angee init` renders the `dev` stack template by default. `--template` takes a
name (`dev`), a pinned name (`dev@v1.2`), a `<repo>//<path>[@<ref>]` reference
whose `<repo>` is a GitHub `owner/name` (cloned over https) or a git URL such
as `git@github.com:owner/name.git` (cloned over ssh), a GitHub URL, or an
absolute path; names resolve from the local template search paths first and
fall back to the template registry (ang-ee/angee-django, or
`ANGEE_TEMPLATE_REGISTRY`). See
[Template References](/cli/templates#template-references) for an example of
each form. A ref that carries a credential, or reaches a repository over
plaintext `http://` or `git://`, is refused. The stack records, in
`template.active`, a ref that resolves to the template it was made from,
pinned as it was given, and `angee stack update --template` re-renders that
template and the templates it chains; see
[The template a stack records](./templates.md#the-template-a-stack-records).
An `--input` (or `--answers` value) the template does not declare is refused,
at init and at update.

### Repositories

A stack template that takes the stack's repositories as inputs is given them
with two repeatable flags:

```sh
angee init /srv/omelas -t <template> --yes \
  --repository git@github.com:phro-gg/angee-omelas.git \
  --extra-source git@github.com:ang-ee/angee-arp.git \
  --extra-source ang-ee/angee-messaging-bridges@main
```

`--repository` fills the template's `repositories` input and `--extra-source`
its `extra_sources` input; what each list means is the template's (typically:
repositories whose addons the stack runs, and repositories it only checks
out). `<repo>` is a URL, the scp-like `git@host:owner/name.git`, an absolute
path, or a GitHub `owner/name`; `@<ref>` names a branch or tag, and may hold a
`/`. The template renders one source per repository, named after the last
element of its path, and a workspace template with a slot prototype checks
each one out; see [Repositories as inputs](./templates.md#repositories-as-inputs)
for the accepted forms, what is refused and what the template receives.

- A flag is sugar for `--input repositories=<JSON array>` (or
  `extra_sources`), so giving both for one input is an error.
- A flag for an input the template does not declare is an error that names
  the input: `stack template "dev" declares no input "repositories", so it
  takes no --repository`.
- On `angee stack update --template`, the flags replace the recorded list.
  Without them the recorded lists are replayed. A source the template no
  longer renders stays in `angee.yaml`, and its slots stay where they are.
- A repository reached over ssh can be given a key of its own; see
  [A key of its own](./manifest.md#a-key-of-its-own).

### Template answers files

`angee init`, `angee stack init`, `angee workspace create`, and
`angee service create` accept repeatable `--answers <file>` flags. Each file
must contain a YAML mapping; an empty file supplies no answers. Use a Copier
answers file from an earlier render, such as `.copier-answers.stack.yml`, or
write one yourself:

```yaml
_src_path: stacks/dev  # Copier metadata is ignored
project_name: notes
debug: true
port: 8080
features: [api, worker]
```

Keys starting with `_`, including `_src_path` and `_commit`, are ignored.
Scalars become strings using the same conversion as template defaults
(`fmt.Sprint`): `true` becomes `"true"`, and `8080` becomes `"8080"`. Lists
become JSON array strings, so the example's `features` is passed as
`["api","worker"]`, the multiselect encoding. Scalar list members are also
converted to strings. A list that holds a mapping is a structured answer, as
Copier records a `type: json` one such as a [repository list](#repositories):
it is passed as the JSON it was, each mapping an object with its keys sorted,
and its booleans, numbers and nulls kept as such, so an answers file that
holds one replays. A mapping as an answer itself is rejected with the file
and key name; non-mapping documents are rejected with the file name.

Values are layered from lowest to highest priority:

1. Template defaults.
2. Stack `workspace_defaults`, for workspace creation only.
3. `--answers` files, in the order given; later files win.
4. `--input key=value` flags.
5. Edits made in the form.

Form origin markers are `default`, `stack`, `answers`, `flag`, and `changed`.
Only values supplied by the stack, an answers file, a flag, or a form edit
are sent as explicit inputs; the renderer resolves template defaults.
Answers files are read by the CLI, including when using `--operator`.
`--interactive` requires a terminal with `TERM` other than `dumb` and
`ANGEE_ACCESSIBLE` unset; it cannot be combined with `--yes`.
For templates with descriptors, answers are validated against declared types
and choices in every mode, including `--yes`, just like `--input`.

```sh
angee init copy --template dev --answers original/.copier-answers.stack.yml --yes
angee stack init dev notes --answers common.yml --answers local.yml --input project_name=notes --yes
angee workspace create fix-123 --template dev-pr-multi --answers workspace.yml --yes
angee service create --template agent --workspace fix-123 --answers service.yml --yes
```

### Init input form

For named or remote templates, `angee init` and `angee stack init` open a
single-screen, scrollable form in a terminal. Inputs follow `copier.yml` order,
with help under each input, choices shown as lists, and value origins marked as
`default`, `answers`, `flag`, or `changed`. Secret inputs are masked. Generated,
immutable, and other read-only inputs appear above the final confirmation.

Use Tab or Enter to move forward, Shift+Tab to go back and edit an answer,
↑↓ to choose a list option, and ←→ to toggle Yes/No. Space toggles multiselect
options. The final `Render the template?` confirmation must be Yes to continue.
No or Ctrl+C aborts with `aborted, nothing rendered`, exits with code 130, and
renders nothing. Terminals shorter than 15 lines page through groups of five
fields using the same keys.

After confirmation, a plain summary is printed to stderr before rendering:

```text
inputs for Initialize stack stacks/dev:
  project_name = notes (changed)
  runtime_mode = process (default)
  api_key = ******** (flag)
```

`--answers <file>` and `--input key=value` pre-fill the form; answers are
validated against declared types and choices, including with `--yes`.
Multiselect values use JSON arrays, for example
`--input 'features=["api","worker"]'`; an empty selection is `[]`.
When no static choices are available, multiselects use validated JSON text.
`--yes` accepts template defaults without prompts or a form, but requires the
input descriptor to be fetched successfully. Missing required answers are
reported together, one per line, naming the exact `--input key=value` flags.

Piped stdin, `ANGEE_ACCESSIBLE=1`, and `TERM=dumb` use line prompts on stdin,
with help and available choices printed to stderr. Boolean questions accept
`y`/`yes`, `n`/`no`, or `true`/`false`. Invalid types or choices produce a warning
and retry the question, up to three attempts. Secret defaults and entered
secret values are omitted from prompt output. EOF returns an error naming the
input and suggesting `--yes` or `--input key=value`; it never opens the form.
Local path templates (absolute paths or refs containing `..`) retain their
existing direct-render behavior without descriptor validation or prompts.

The init commands bootstrap a new root, so they tolerate a missing operator: if
`ANGEE_OPERATOR_URL` (or `--operator`) is set but the operator is not reachable,
init prints a notice and renders the template locally instead of failing. A
reachable operator still handles init remotely.

`angee stack update` regenerates the derived runtime files from `angee.yaml`.
With `--template` it first re-renders the stack template `template.active`
records, at the ref it records, with its whole chain (chained templates' own
chains included), including files such as `AGENTS.md`, replays the answers
`template.answers_file` holds, then structurally merges `angee.yaml` and
regenerates runtime files. User-added manifest keys and operator-managed state
(`operator`, `workspaces`, `port_leases`, and allocated port values) survive.
A source declared by hand survives, while a source the template also renders
takes the template's definition, replacing local edits to it. So does `vcs`,
when the template renders one: it is the default for slots created after it,
since every existing slot that names no mode keeps the `vcs` it was created
with, and one recorded before angee recorded that is given the stack's old
`vcs` by the update, which freezes the stack's old `vcs` for it (right
unless it was edited by hand since the slot was created). The update reports
`~ vcs (<old> to <new>)`, and `~ workspaces/<workspace>/sources/<slot>` for
each slot it pinned.
Rendered files are tracked: unchanged template files update or delete
automatically, while locally edited or ambiguous legacy files are preserved and
reported as conflicts. Use `--overwrite` to replace conflicts. `--dry-run`
prints all changes without writing. Bare `stack update` remains derived-files
only; template reconciliation needs the stack's recorded Copier answers file.
Repeatable `--skip <path-or-pattern>` keeps matching existing ordinary files
untouched, including files removed from the newer template. A matching file
that does not exist is still added. Skip patterns cannot match stack documents,
Copier answers, or reconciliation state, and any unskipped conflict still stops
the update.

### Interactive template updates

Open the input form before re-rendering an existing target:

```sh
angee stack update --template -i
angee workspace update fix-123 -i
angee service update worker --template -i
```

`--interactive` / `-i` pre-fills the previous render's answers, marked
`recorded`. Workspace values come from stack `workspace_defaults` overlaid
with the workspace's persisted inputs. Immutable inputs appear read-only.
Secret questions without recorded answers start empty and display
`(not recorded)`; entered secrets remain masked.

Repeatable `--answers <file>` values override recorded answers, and
`--input key=value` overrides answers files. These options also work without
`-i`. The form titles are `Update stack from <ref>`,
`Update workspace <name> from <ref>`, and `Update service <name> from <ref>`.
Confirm with `Re-render the stack?`, `Re-render the workspace?`, or
`Re-render the service?`. Only form edits and explicit answers/flags are
submitted as overrides. If none are submitted, Angee prints `no input changes`
and still re-renders. `--overwrite` and the stack/service `--dry-run` flags
retain their usual behavior. Stack template updates remain local-only;
workspace and service forms also work through `--operator`.

`-i` requires an interactive terminal. With `--yes`, piped stdin,
`ANGEE_ACCESSIBLE=1`, or `TERM=dumb`, it fails with
`--interactive requires a terminal; pass --input/--answers instead`.

All three template update paths reject explicit changes to immutable inputs,
including changes supplied without a form. The error names the input:
`template input <key> is immutable; it was rendered as "<old>"`.
For secret inputs the reason is
`template input <key> is immutable; it cannot change after the first render`,
without exposing the previous value.

## Runtime

```sh
angee build [service...]
angee up [service...] [--build]
angee dev [--build] [-d]
angee down
angee start <service>...
angee stop <service>...
angee restart <service>...
angee logs [service-or-job...] [--follow] [-n <lines>]
```

`angee up` starts container services only. `angee dev` starts container services
detached and follows their logs alongside the local-process services, replaying
only the recent container backlog rather than the whole accumulated history. If a
container is recreated while `angee dev` runs — for example by `angee restart`
from another shell — the follower re-attaches to its logs. Ctrl-C stops the local
processes and log stream while containers remain running; `angee down` performs a
full shutdown. Runtime actions are routed by each service's `runtime` value.

`angee start` checks all requested services first, then starts them in
the order given without starting dependencies. After a template update,
`start` applies the current definition to stopped services. Use `restart`
when a running service needs the change.

- Local services that are running or launching are left alone. A service
  in restart backoff receives the current definition. If a service is
  stopping, retry after it stops. A newly declared local service needs
  a supervisor restart before `start` can use it.
- For an exited or created container, Compose runs `up -d --no-deps`.
  Compose can recreate it if the configuration or image changed. Running
  and restarting containers are left alone. Use `angee service up` to
  create a missing container.

Upgrade the CLI and operator together for remote batch starts. If an older
operator rejects `POST /services/start` with HTTP 405, the CLI starts one
service at a time. That operator cannot check the whole selection first
or apply updated definitions on start.

`angee down` stops local processes before their Compose dependencies.
If Angee cannot confirm the local stop, Compose services stay up. Check
the supervisor on the reported port and retry. Once you have verified
that the local processes have stopped, you can also run the Docker
Compose command shown in the error on the stack host.

`angee dev` reports a failed bring-up. Once the jobs it started have finished,
a job that exited non-zero, or services and jobs the runtime skipped because a
dependency failed, produce one summary line, and the command exits non-zero:

```text
job "deps" failed (exit 1); 3 skipped: codegen, frontend, storybook; see `angee job logs deps`
```

In the foreground the line appears as soon as the jobs finish, while the rest of
the stack keeps running, and again when dev ends. `angee dev -d` starts the stack
in the background, then waits for its jobs before returning, up to
`ANGEE_JOB_TIMEOUT` (default `30m`, `0` waits indefinitely). When the wait runs
out, it names the unfinished jobs and exits non-zero; Ctrl-C stops the wait.
The stack keeps running in every case.

A job waiting on a service the runtime keeps restarting would wait as long as
the crash loop lasts. Both forms print it once while they wait, such as
`job migrate is waiting for service db: restarting (exit 1, 3 restarts)`. A
service still restarting when the jobs finish is part of the summary line.

The process-compose supervisor for local services stays up after every local
process has ended, until `angee down` (or Ctrl-C for a foreground `angee dev`),
so the states and logs of finished and skipped processes remain readable and
`angee job run` and `angee restart` keep working.

`angee logs` also takes job names and shows the output of a job's last run.

`angee logs` shows the last 200 lines of each service or job, and `--follow`
replays those 200 before following live. `-n`/`--tail <lines>` asks for
another number, up to 10000; `0` means the default. The operator's log reads
and streams take the same `tail` (see the [Operator API](/operator/api)).

A local service or job is read from its process-compose supervisor, which
holds its last 1000 lines. With `--follow`, a local service replays at most
256 of them: process-compose drops the newest lines of a longer replay, so a
larger tail is refused with an error naming the service's log file. A service
the running supervisor has not loaded, such as one declared after `angee dev`
started, is reported at once as not found, rather than waited on. A read
while process-compose replaces a service with its updated definition (during
`angee up` or `angee restart`) fails with a conflict; retry it once the
service has restarted.

When a read covers more than one service, every line is labelled with its
service name, as docker compose labels its services' lines:

```text
api    | listening on :8000
worker | ready
```

The process-compose supervisor keeps only the last 1000 lines of each local
process in memory, and loses them when it exits. Each local service and job
also writes its output to `run/logs/<name>.log` under the stack root, one line
per output line with its time and level, as it arrives:

```text
2026-10-11T08:38:56.120+02:00 INF Unrecoverable error: RuntimeError('generator raised StopIteration')
```

process-compose rotates the file at 10 MB and keeps three rotated files beside
it. The supervisor writes its own log to `run/process-compose.log`, unless
`PC_LOG_FILE` names another file.

When the stack's env file or angee's environment sets `PC_API_TOKEN`, or
`PC_API_TOKEN_PATH` naming a file that holds the token, the supervisor requires
that token on its API, and angee sends it. angee reads it as process-compose
does: `PC_API_TOKEN` when it is set and not empty, else the contents of the
file, with surrounding whitespace trimmed. A relative path is from the stack
root. A file that can't be read gives no token, in process-compose and angee
alike. process-compose refuses a token shorter than 20 characters.

## Services

```sh
angee service create --template <template> --workspace <name> [--name name] [--answers <file> ...] [--input key=value ...] [--yes | --interactive]
angee service update <name> [field flags]
angee service update <name> --template [-i] [--answers <file> ...] [--input key=value ...] [--dry-run] [--overwrite]
angee service destroy <name> [--stop=false]
angee service list
```

Field-based `service update` is unchanged. With `--template`, Angee recovers the
service's recorded template, workspace binding, inputs, and port allocations;
re-renders `service.yaml` and build assets; and recursively three-way merges the
service entry. Independent local and template map changes are preserved. A
same-field or asset conflict fails before writing unless `--overwrite` is set.
Service identity, workspace binding, and existing allocations cannot be changed
through template inputs. With `--dry-run`, conflicts are reported without
writing and without turning the preview into a failed apply.
Use `-i` to review recorded answers before rendering; see
[Interactive template updates](#interactive-template-updates).

```sh
angee service init <name> [flags]                       # field-based
angee service create --template <ref> --workspace <ws>  # template-based
angee service update <name> [flags]
angee service destroy <name> [--stop=false]
angee service list  # alias: ls
angee service start <service>...
angee service stop <service>...
angee service restart <service>...
angee service logs <name> [--follow] [-n <lines>]
```

`service list` prints each service's name, runtime and status. A failed service
shows `failed (exit 1)`, or `failed` with the reason `could not start`, in
place of the runtime's status. A service the runtime is restarting shows
`restarting`, with a local service's last exit and restart count, such as
`restarting (exit 1, 3 restarts)`; a local service running again after
restarts shows their count, such as `running (2 restarts)`. A service the
runtime skipped gets a fourth column naming the failed job or service its
dependency chain stopped at, such as `job deps failed (exit 1)`; `--json`
carries it as `reason`, beside `outcome`, `exit_code` and `restarts`.

`service init` builds a service from explicit flags (image, command,
env, ports). `service create` renders a Copier template with
`_angee.kind: service` into the stack — useful for bundling agent
runtimes or other reusable service shapes that need a Dockerfile and
multiple inputs. See [Templates](/cli/templates) for the template
contract.

`service init` flags:

```sh
--runtime container|local
--image image
--command arg
--env key=value
--mount uri
--port spec
--workdir uri-or-path
--start
```

`service create` flags:

```sh
--template <ref>      template ref or absolute path (required)
--workspace <name>    target workspace (required)
--answers <file>      repeatable; load YAML template answers (see Template answers files)
--input key=value     repeatable; passed to the Copier template
--yes, -y             accept defaults and supplied inputs without prompting
--interactive, -i     review template inputs in the form (requires a terminal)
--name <name>         override the resolved service name (default: agent-${workspace.name})
--start               start the service after create
```

`service create` resolves a bare template name as `services/<name>`; references
containing `/` and remote URLs pass through. In an interactive terminal, the
form appears when required inputs are missing or values are invalid, or when
you request it with `--interactive` / `-i`. If inputs are already satisfied,
creation proceeds without prompts. The form title is
`Create service from <ref>` and its confirmation is `Create the service?`.

`--yes` / `-y` never prompts, and rejects missing required inputs or invalid
answers. It cannot be combined with `--interactive` / `-i`. With piped stdin
or scripted accessibility mode, missing required inputs trigger line prompts;
when nothing is missing, creation proceeds without prompts. `-i` requires a
terminal. Absolute template paths and refs containing `..` keep their direct
rendering behavior without descriptor validation or a form. See
[Template answers files](#template-answers-files) for file format, validation,
and input precedence.

If `--runtime` is omitted, `--image` creates a container service and
`--command` creates a local service.

## Jobs

```sh
angee job list  # alias: ls
angee job run <name> [--input key=value ...] [--chained-restart]
angee job logs <name> [--follow] [-n <lines>]
```

`job list` shows the latest run the runtime holds for each job: `never-run`,
`pending`, `running`, `completed (exit 0)`, `failed (exit 1)`, `skipped` or
`unknown`. A skipped job, or one whose command could not start, gets a reason
column. The runtime keeps a run until the stack goes down (the process-compose
supervisor exits, or the job's container is removed), so after `angee down`
native supervisor jobs read `never-run`. Isolated held-job attempts retain their
status in durable operation receipts. `--json` carries `status`, `exit_code` and
`reason`. `job logs` shows the last 200 lines of a job's last run (or `-n`
lines) for as long as the runtime keeps it. A local job's output is also
written to `run/logs/<name>.log`.

`job run` writes the job's output when it ends; for a local job, that is every
line the supervisor holds (the last 1000), and a failure names the job's log
file, which holds all of it. Each run appends to the file.

`job run` executes the declared job command and writes the job output to stdout.
`--chained-restart` follows a successful run by restarting its downstream jobs
and services in dependency order; a failed prerequisite blocks its descendants.

For jobs declaring [`holds`](/cli/manifest#hold-services-during-a-job-chain),
held services stop before any selected job runs. Without `--chained-restart`
they remain stopped after the requested job, even on success. With the flag,
all selected jobs must succeed before the held and dependent services are
reapplied once. Failure or cancellation leaves successfully held services
stopped. The operation's service-node messages distinguish a stopped hold,
a failed stop, and a successful resume.

Isolated local job output is retained on the operation's job node. `job logs`
reads that bounded redacted output after the runtime attempt exits; `--follow`
waits for the selected attempt to finish. Later ordinary native generations take
precedence for status, logs and prerequisite checks. Recovery refuses a newly
added service if registering it would replace the shared project; already resumed
held services are stopped again before reporting that failure.

## Sources

```sh
angee source list  # alias: ls
angee source fetch <name>
angee source status <name>
angee source pull <name>
angee source push <name> [--ref ref]
```

Implemented source materialization is `git` and `local`. `source pull` is
the top-level "update from upstream" operation: it fetches and
fast-forwards the cached source's tracking ref. `source fetch` and
`source pull` first point the cache's `origin` at the source's `repo` in
`angee.yaml` (see [Sources](/cli/manifest#sources)).

A source that names an SSH key of its own (`auth.ssh_key_secret`) is cloned,
fetched, pulled and pushed with that key and no other, without the user's
ssh configuration, and so are the workspace slots cut from it. While the
secret is not set, these commands stop before git runs, with cause
`source_key_missing`; see [A key of its own](./manifest.md#a-key-of-its-own).

The per-source `diff` and per-slot convergence operations (`merge`,
`rebase`, `merge-abort`, `rebase-abort`, `rebase-continue`, `publish`)
do not yet have CLI subcommands — they're reachable via the operator's
REST + GraphQL surfaces (`GET /sources/{name}/diff`,
`POST /workspaces/{name}/sources/{slot}/{merge,rebase,...}` and the
matching `sourceDiff` / `workspaceSource*` GraphQL mutations). See
[Operator API](/operator/api).

## Workspaces

```sh
angee workspace create <name> --template <template> [--ttl duration] [--answers <file> ...] [--input key=value ...] [--yes | --interactive] [--sync]
angee workspace update <name> [-i] [--ttl duration] [--answers <file> ...] [--input key=value ...] [--overwrite]
angee workspace list  # alias: ls
angee workspace get <name>
angee workspace status [name]
angee workspace logs <name> [--follow]  # deprecated: prints nothing (#110)
angee workspace git <name>
angee workspace push <name> [--ref ref]
angee workspace sync-base [name] [--merge|--rebase]
angee workspace repair [name]
angee workspace open <name> [--editor vscode|idea|gh-desktop]
angee workspace destroy <name> [--purge]
```

`angee ws` is an alias for `angee workspace`, so `angee ws ls` and
`angee ws status <name>` are equivalent to their long forms.

When a slot starts from its fetched base and the cache's local base holds
commits the remote base lacks, `workspace create` and `workspace repair`
report a warning with both refs and commit IDs. Text commands print warnings
on stderr; `--json` includes them in the result's `warnings` field.

`workspace update -i` reviews recorded answers before re-rendering; see
[Interactive template updates](#interactive-template-updates).

`workspace create` accepts repeatable `--answers <file>` flags, `--yes` / `-y`,
and `--interactive` / `-i`. A bare template name is described as
`workspaces/<name>`; references containing `/` and remote URLs pass through.
Preflight applies the stack's `workspace_defaults` before answers files and
`--input` flags. See [Template answers files](#template-answers-files) for the
YAML format, validation, and complete layering order.

In an interactive terminal, the form appears when preflight reports missing
required inputs or invalid values, or when requested with `-i`. With all inputs
satisfied and no `-i`, creation proceeds without prompts. The form title is
`Create workspace <name> from <ref>` and the confirmation is
`Create the workspace?`. Preflight runs again after the form and creation
fails if required inputs are still missing or values remain invalid.

`--yes` never prompts and cannot be combined with `-i`; `-i` requires a
terminal. Piped stdin, `ANGEE_ACCESSIBLE=1`, and `TERM=dumb` use line prompts
when required inputs are missing, and proceed without prompts when all inputs
are satisfied. Absolute template paths and refs containing `..` skip the form
and retain preflight validation.

`create --sync` reconciles a worktree left behind by an earlier create that
failed after materializing it: it removes that one leftover worktree and
re-adds it, instead of failing with `already exists and is not empty`. It
only reclaims a genuine git worktree at the destination and never touches
sibling worktrees that share the same source cache. (A stale "missing but
already registered" worktree is reclaimed automatically, without `--sync`.)
A jj slot left behind is kept as it is instead, working copy and all (see
[jj slots](#jj-slots)).

Workspaces are a **pure file primitive**: `create`/`update` render a Copier
template and materialize git or local sources. They do **not** own service
lifecycle: a stack's services and jobs reach a workspace through
`workspace://` mounts, `workdir` and env, and run as any other service (see
[Workspaces and stacks](/operator/templates#workspaces-and-stacks)). A
workspace template that declares `chain` or `chain_root` is refused
([#110](https://github.com/ang-ee/angee-operator/issues/110)), and so is
`workspace update` of a workspace created from such a template before then:
destroy it and create it again. `workspace logs` is deprecated: a workspace
has no logs of its own, so it prints only a note on stderr. Read the logs of
the services and jobs that mount the workspace with `angee logs <service>`.

`workspace destroy --purge` deletes the workspace's directory, everything in
it included. The operator does not know about a stack that lives inside a
workspace's directory, such as one a chaining template rendered before #110,
and does not stop it. Stop any such stack first (`angee stack down --root
<that stack's root>`), or its containers keep running, and with a restart
policy keep restarting, after their files are gone.

When run from inside `$ANGEE_ROOT/workspaces/<name>/...`,
`angee workspace status`, `angee workspace sync-base` and
`angee workspace repair` may omit the name.

For git worktree sources, the branch recorded in the workspace manifest is the
workspace identity. `sync-base` updates that branch from its base ref (normally
`origin/main`) without switching to another branch; push commands refuse
sources whose current branch does not match the manifest branch.

`sync-base` acts on the slots whose manifest entry names a mode that syncs: a
`worktree` slot and a `jj` slot. A slot that names no mode is skipped, even a
jj slot under `vcs: jj`, so a work-state `.work` slot is left to its own
workflow; the `workspace source` verbs still reach it. With neither flag,
each slot is synced its own way: a worktree slot by merging the base into its
branch, a jj slot by rebasing. `--rebase` rebases every slot; `--merge`
merges every worktree slot and is refused, before anything is fetched, for a
workspace with a slot whose manifest names mode `jj`. sync-base checks every slot, fetches it and resolves
its base before it syncs any, so a refusal leaves every slot as it was.
The same contract is exposed through the operator REST and GraphQL APIs:
workspace status includes `sources[].branch`, `sources[].current_ref` /
`currentRef`, `sources[].state`, and top-level `state: discrepancy` when any
source is on the wrong branch. The operator also exposes `POST
/workspaces/{name}/sync-base` and GraphQL `workspaceSyncBase`.

`workspace push` and `workspace source push` without `--ref` leave alone a
source that has no upstream and no commits of its own beyond its base, so an
untouched source does not leave an empty branch on the remote. A worktree
source cut without a branch starts on a detached HEAD at its base; once it
has commits, push refuses it, because there is no branch to push. Publish it
instead with `angee workspace source publish <workspace> <slot> --branch
<name>`, which creates that branch at the current commit and pushes it with
upstream tracking. Publish without `--branch` also reports `nothing to
publish` for a source with no upstream and no commits beyond its base.

Publish without `--remote` goes where git itself would push the branch: its
`pushRemote`, else `remote.pushDefault` (which the source's `push_default`
sets), else the remote it tracks, else `origin`, else the only remote. When
git names none, as with several remotes and no push default, publish asks
for `--remote` and quotes git's reason. A remote the slot doesn't have is
refused, and so are the canonical remote and a branch that matches none of
the target remote's `branches` patterns, all before anything changes: on a
detached slot, a refused publish creates no branch.

"Commits of its own" are commits that neither the base ref nor its remote
counterpart (`<remote>/<ref>`, origin's when it has one) holds, so commits a
source gained from `sync-base` do not count. `workspace destroy` and the
`pushed` flag in `workspace status` and `source status` use the same measure,
and for a source on a detached HEAD they count only commits that no branch,
remote branch or tag holds. A `clone` source, like a source cache, is a
repository of its own whose branches go with it, so without an upstream, or
on a detached HEAD, it counts every commit that no remote branch or tag holds
(git keeps fetched tags with local ones). Only commits reachable from the
checked-out commit are counted, not other local branches or a stash. The
`ahead`, `behind` and `diverged` states count against the source's
upstream, else the base `sync-base` brings in: the base ref's remote
counterpart, or the base ref as the cache has it when no remote has it (a
tag, a commit, a branch only the cache holds). A slot is cut there too (see
*The base* under [Remotes](./manifest.md#remotes)), so a slot just cut or
synced reads clean, whatever the cache's own `<ref>` holds.

### Repairing missing source slots

Sources are materialized when a workspace is created. A source slot added
later to `workspaces.<name>.sources` in `angee.yaml` is not created by
`workspace update` or by lifecycle commands, so it is missing on disk.
`workspace status` and `workspace git` report such a slot with state
`missing`. `sync-base`, `push` and the `workspace source` verbs refuse to run
(HTTP 409) before touching any slot when a slot they act on is missing, is a
dangling link, or (for a git slot) is a directory that is not its own
checkout, naming the slot and pointing at `workspace repair`.

`angee workspace repair [name]` brings the workspace's slots in line with the
manifest:

- A slot whose path is missing (or, for a git slot, holds an empty directory)
  is materialized the way `workspace create` cuts it: a worktree of the source
  cache on the slot branch (or detached at its base when it has no branch), a
  clone, or a link for a `local` source, honouring `mode`, `ref` /
  `default_ref` and `subpath`, after the same source-cache refresh. A slot
  deleted from disk is cut again on its existing branch.
- Anything else at a slot's path is never changed. A slot is reported `ok`,
  or `needs-attention` when it is dirty, diverged, on the wrong branch or
  cannot be read, or when its path holds a dangling link or a directory that
  is not the slot's checkout.
- A slot that cannot be materialized is reported `failed` and nothing is left
  at its path (a branch the attempt created in the source cache stays); the
  other slots are still repaired.

Each line of output is `slot`, action (`created`, `ok`, `needs-attention`,
`failed`), reason and path; `--json` prints the full result, including each
slot's post-repair status. The command exits non-zero when any slot failed.
Repairing a repaired workspace changes nothing. Repair refuses a workspace
whose directory does not exist: materialize that with `workspace create`
instead.

```text
app	ok	clean	/srv/stack/workspaces/feature-a/app
lib	created	worktree on branch "feature-a", base main	/srv/stack/workspaces/feature-a/lib
```

### Update scopes

"Update" has three scopes, all in the same family of git operation:

| Scope | CLI | Meaning |
| --- | --- | --- |
| Whole source | `angee source pull <name>` | Fetch + fast-forward the cached top-level source. |
| One workspace slot | `POST /workspaces/{name}/sources/{slot}/pull` / GraphQL `workspaceSourcePull` | Fast-forward a single workspace slot's worktree from its tracking ref. No CLI subcommand yet. |
| All slots of a workspace | `angee workspace sync-base [name] [--merge\|--rebase]` | Merge or rebase each slot that names a mode (worktree or jj) against its declared base ref: by default a worktree slot is merged and a jj slot rebased. Stays on the workspace branch. |

### Per-workspace source slots

Slot-level git operations are reachable as `angee workspace source <op>`:

```sh
angee workspace source fetch <workspace> <slot>
angee workspace source pull <workspace> <slot>
angee workspace source push <workspace> <slot> [--ref ref]
angee workspace source diff <workspace> <slot> [--ref ref]
angee workspace source merge <workspace> <slot> <ref>
angee workspace source rebase <workspace> <slot> <ref>
angee workspace source merge-abort <workspace> <slot>
angee workspace source rebase-abort <workspace> <slot>
angee workspace source rebase-continue <workspace> <slot>
angee workspace source publish <workspace> <slot> [--remote name] [--branch name]
angee workspace source migrate <workspace> <slot> [--to jj|worktree]
```

Convergence ops (`merge`/`rebase`/aborts/continue/publish) return a
`GitOpResult{ok, conflicted, conflictFiles, message}` — print as text
or `--json`. A git slot that stops on conflicts returns `conflicted` with
`ok` false and stays mid-merge or mid-rebase; a jj slot records the conflict
in its commits and returns `ok` and `conflicted` together.

### jj slots

A slot whose mode is `jj` (or that names none under `vcs: jj`) is a jj
workspace of its source's cache or local store; see
[jj slots](/cli/manifest#jj-slots) for how it is made and named.

- `workspace create` checks that this machine can run jj slots (jj with
  `jj workspace add --colocate`, git 2.48 or later, not Windows) and that
  each slot's primary is where the manifest says, before it cuts any slot,
  and refuses with code `PRECONDITION_FAILED`, cause `jj_unavailable` and a
  hint otherwise. A name the primary already has for another stack's slot is
  a `CONFLICT` naming it.
- `create --sync` keeps a jj slot that is still its workspace's checkout as
  it is, so its uncommitted work and its working-copy commit stay; it never
  forgets and re-adds a slot. A slot whose directory is gone is added again
  by `create` of a declared workspace and by `workspace repair`. A rollback
  removes the jj slots it made, forgets their workspaces, and puts back an
  empty directory a slot was made in.
- `workspace status` and `workspace git` read a jj slot through jj: `dirty`
  when its working-copy commit has changes, including an edit no jj command
  has recorded yet, `ahead`, `behind` or `diverged` against its bookmark's
  remote bookmark, else its base, and never `branch-mismatch`. A slot that
  holds a conflicted commit, as a rebase in it can leave, prints
  `conflicted:` and up to ten of its conflicted files after its state, whatever
  the state is. `--json` adds `conflicted`, `conflict_paths`, `change_id`,
  `base_behind` and `untracked_paths` (see the
  [operator API](../reference/operator-api.md)).
- `workspace destroy` refuses while a jj slot holds work nothing else does,
  as status reports it, and while a git or jj repository sits inside the
  slot, which jj does not record, naming each. `--purge` forgets the slot's
  jj workspace and leaves no git worktree registration.
- `workspace sync-base` rebases a jj slot onto its base: it fetches every
  remote into the slot's repository (`jj git fetch --all-remotes` in the
  slot; never into a `kind: local` store, which is rebased onto its base as
  the store has it), then runs `jj rebase -b @ --onto <base>` in the slot,
  where the base is the slot's ref on the source's clone remote
  (`main@origin`), else the local bookmark. There is no uncommitted-changes
  refusal: the working-copy commit rides along. A conflict is recorded in
  the slot's commits, as jj does, and reported on that slot's state
  (`conflicted`, `conflict_paths`, and `conflicted: <paths>` after the state
  in the text output), and the sync goes on to the next slot. Resolve it in the
  slot with jj. Any other failure ends the sync with jj's own words
  (`... failed. jj: Error: ...`).
- A rebase rewrites the commits it moves, so a slot whose commits were
  already published gets new ones, and the next publish force-updates its
  remote branch. A bookmark on those commits that nothing has checked out
  moves with them, as jj moves it, and a pushed one force-updates, with a
  lease, on its next publish.
- sync-base and `workspace source rebase` refuse a jj slot that holds files
  jj does not track (the untracked paths `jj status` lists, such as one over
  `snapshot.max-new-file-size`), naming them, with cause `untracked_paths`,
  before anything is fetched: a base that adds the same path would have the
  local file kept over its own, and the next snapshot record it as undoing
  the base's. jj cannot be asked the same of an ignored file, so when jj
  warns while it rebases a slot (it skipped updating a file the working copy
  held), its words are on that slot's `error` in sync-base, and in the
  result's `message` for the slot's rebase.
- A slot's sync that fails after other slots synced, such as a git slot that
  stops on conflicts after a jj slot was rebased, names the slots synced
  before it, which stay synced.
- A rebase also rewrites every descendant of those commits, so sync-base and
  `workspace source rebase` refuse a jj slot when another checkout holds some
  of them: another jj workspace's working-copy commit (a slot stacked on this
  one's commits, in this stack or another sharing the cache), or a branch a
  git worktree of the same cache has checked out at one of them. The refusal
  names them, with code `PRECONDITION_FAILED` (HTTP 409) and cause
  `shared_commits`, and sync-base checks every slot first, so it rebases
  none. The worktrees are the cache's, whether or not the slot has a `.git`
  of its own, and a worktree jj would move the branch of is left detached
  from it. So is a rebase that would rewrite a commit jj holds immutable (one a
  tag or an untracked remote bookmark holds), with cause
  `immutable_commits`, naming the commits, before jj's own rebase would
  refuse it partway through the sync. A machine that cannot run jj slots
  refuses sync-base and rebase of one with cause `jj_unavailable`.
- `workspace source rebase <workspace> <slot> <ref>` rebases a jj slot the
  same way onto `ref`, in jj's spelling (`main@origin` for a remote
  bookmark, not `origin/main`), and returns `ok` and `conflicted` with the
  files for a recorded conflict. `merge-abort`, `rebase-abort` and
  `rebase-continue` are refused with `INVALID_INPUT`: a jj slot never has a
  merge or rebase in progress.
- `workspace source publish <workspace> <slot> [--remote name] [--branch
  name]` publishes a jj slot's commits under a branch: `--branch`, else the
  slot's manifest `branch` (a jj slot is on no branch, so one of them is
  needed). The remote is `--remote`, else the one git pushes that branch to
  from the slot, in the order a git slot's publish follows, and is always
  named to jj. A publish to a remote other than that default records it as
  the branch's push remote (`branch.<branch>.pushRemote` in the source
  cache's git config, replacing what it had, as `git push -u` replaces an
  upstream), so the slot's status, and later publishes, follow it. A
  `kind: local` store's git config is the user's and is never written: the
  push goes through, a warning in the result says the remote was not
  recorded, and status keeps counting against the store's default push
  remote.
  Publish sends the commit under the working copy, `@-`, so the
  slot must hold nothing uncommitted: changes in its working-copy commit are
  refused with `uncommitted_changes` and jj's command that commits them, and
  untracked paths with `untracked_paths`. The commits it sends are those
  since the branch on the remote, else since the base; with none, publish
  answers `ok` with `nothing to publish` and pushes nothing. Of those the
  remote does not hold yet, one with conflicts or with no description is
  refused before anything changes, naming each, with code
  `PRECONDITION_FAILED` and cause `conflicted_commits` or
  `undescribed_commits`, since jj would refuse to push it. Otherwise publish
  runs `jj bookmark set <branch> -r @-` and `jj git push --remote <remote>
  --bookmark <branch>`; the canonical remote and a branch the remote's
  `branches` refuse are refused first, as for a git slot, and so, with
  `INVALID_INPUT`, is a branch that is not the slot's to set: one a git
  worktree of the same source has checked out, which moving it would leave
  on no branch, and one the remote has that this repository does not track
  (someone else's), which jj would not push over. So is a branch that exists,
  here or on the remote, and is not the slot's (one it neither names in the
  manifest nor holds only its own commits on), such as `--branch develop`,
  which publish would move onto the slot's commits. A branch that holds
  work the slot does not is refused with `PRECONDITION_FAILED` and cause
  `branch_moved`, naming the commits: a collaborator's commit pushed onto
  it, or a collaborator's new version of one of the slot's commits, fetched
  since. The push would drop them, though jj's lease passes once they are
  fetched. The remote branch may hold the old versions of the slot's own
  commits that a rebase leaves behind; the slot's own bookmark may point
  only into the slot's history. Merge what the refusal's hint names into
  the slot (`workspace source merge <workspace> <slot> <ref>`), then
  publish: the remote branch that holds the commits (`<branch>@<remote>`,
  which may be another remote than the publish's), else the slot's own
  branch, else, when that is conflicted and no remote's holds them, each
  commit by id. A branch already on one remote publishes to another that
  does not have it yet: publish tracks it there first, as jj requires. A
  working-copy commit with
  two parents has no one commit to publish (`PRECONDITION_FAILED`), and a
  slot that moved while its publish was checked is a `CONFLICT` to retry.
  Any other refusal (jj's lease, a remote's hook) fails with jj's own words,
  with cause `push_failed`.
- A publish of a branch a rebase rewrote, such as after `sync-base`,
  force-updates the remote branch with jj's lease, which refuses when the
  remote branch moved since the slot last fetched it.
- `workspace source push` and `workspace push` publish a jj slot to its
  default remote, under `--ref` when given, else the slot's branch, and
  leave alone a slot with nothing to send; one with commits and no branch is
  refused with cause `detached_head`, pointing at publish. `workspace push`
  walks the slots whose manifest names a mode (`worktree`, `clone`, `jj`),
  checks and plans every one before it pushes any, and skips a slot that
  names none, even a jj slot under `vcs: jj`, and a jj slot of a `kind:
  local` store, the user's, which its own publish reaches.
- `workspace source merge <workspace> <slot> <ref>` merges `ref`, in jj's
  spelling, into a jj slot: `jj new @- <ref> -m "Merge <ref>"`, then `jj
  new`, so the merge is the commit under a fresh working copy and the next
  publish sends it. It refuses what the working copy holds, as publish does,
  and a described working-copy commit with no changes, which the merge would
  leave behind (`jj new` first makes it the commit the merge builds on). It
  makes no merge of a ref the slot already holds. A conflict is recorded
  in the merge commit and answered as `ok` and `conflicted`.
- `workspace source fetch` fetches every remote into a jj slot's repository
  (`jj git fetch --all-remotes` in the slot), but never into a `kind: local`
  store (`INVALID_INPUT`), and `workspace source diff` diffs its
  working-copy commit, or, with `--ref` in jj's spelling, the commit under
  it against that ref.
- `workspace source pull` is refused for a jj slot with `INVALID_INPUT` and
  cause `jj_slot_unsupported`: jj takes in a base by rebasing onto it, so
  the hint names `workspace sync-base`, and the slot's own fetch and rebase.

### Migrating a slot

```sh
angee workspace source migrate <workspace> <slot> [--to jj|worktree]
```

`migrate` moves a slot of a git source between a git worktree and a jj slot
of the source's cache, keeping its commits and every file it holds that
neither tracks (`node_modules`, `.venv`, `.env` and the like, which `git
worktree remove` would delete), and records the slot's new `mode` in
`angee.yaml`. Without `--to` the slot becomes the other of the two; a slot
already in the mode asked for is left as it is. It answers a
`GitOpResult` whose `message` says what it did and whose `source` is the
slot's status after it.

1. The slot is checked: a repository of its own below its top (a `.git`
   or `.jj`, such as a clone made in it) must be inside a directory the
   migrate moves whole, else it is refused (`nested_repositories`, naming
   them): to a worktree, a directory that holds no tracked file; to jj, a
   directory git ignores whole, even beside a sibling it re-includes
   (`vendor/other/` under `/vendor/*` with `!/vendor/keep/`), since jj
   records nothing of a repository in its working copy. So a package's
   clone under an ignored `node_modules/` or `.venv/` moves with it, either
   way, and one in a tracked directory is refused, either way. A worktree
   must be on its branch with no changes to tracked files
   (`branch_mismatch`, `uncommitted_changes`), including
   files git is told not to look at (skip-worktree, assume-unchanged), and
   no submodules; one that names no branch must hold no commits beyond its
   base (`detached_head`), since a jj slot on no branch starts at the base.
   A jj slot must hold nothing in its working copy: no changes
   (`uncommitted_changes`), no files jj does not track (`untracked_paths`),
   no description on an empty working-copy commit, and no conflicted commit
   under it.
2. For a jj slot, the slot's `branch` is set on the commit under its working
   copy: created there, or moved forward, but never past commits the slot
   does not hold (`branch_moved`, with the merge that takes them in), and
   never while another git worktree has it checked out
   (`branch_checked_out`). The slot must be the jj workspace this stack made
   at its path (`slot_not_held`).
3. The migrate is recorded under `run/migrate/`, and the slot renamed aside
   in its own directory (`.angee-migrate-…`), which keeps its `.git` and
   `.jj` links working, and its git registration alone pointed at it (no
   other worktree of the cache is touched). It is checked again there, all
   of step 1, and its untracked and ignored entries recorded.
4. The new checkout is made at the slot's path, of the same commit: a jj
   workspace named as `workspace create` names one (the source's cache is
   colocated with jj first), on the slot's branch; or a git worktree on that
   branch, or detached at the commit for a slot on no branch.
5. The recorded entries are renamed into it, each whole, and the manifest
   records the new mode.
6. The old checkout is read again, and removed, and only its own git
   registration dropped, which drops its `HEAD` reflog and its
   `refs/worktree/*` with it, as `workspace destroy` does; a jj slot's
   workspace is forgotten. One that holds anything written into it since
   its files were carried across (by a
   shell or a server whose working directory was in it) is kept instead,
   with its jj workspace, and the message says where and what to do;
   `workspace destroy` refuses while it is there, as it refuses while
   anything a migrate set aside (`.angee-migrate-…`) sits beside a slot.

Untracked files that git did not ignore become changes in the jj slot's
working-copy commit, since jj records every file it does not ignore; the
message lists them. A failure before the manifest is written rolls back
what was done, in reverse, so the slot is the checkout it was, with its
files and branch. An entry carried across that the old checkout holds
again by then, written into it meanwhile (a watcher rebuilding
`node_modules/`), is not deleted: the carried copy is kept beside the slot,
outside both checkouts, in `.angee-migrate-<id>-kept/<slot>/`, whose
`.gitignore` hides it from a checkout around it, and the error names it;
the new checkout is removed only once it holds none of the entries the
migrate carries across. A
rollback that cannot finish stops (since what comes after would delete
what it could not put back) and fails with `INTERNAL`, cause
`migrate_incomplete`, naming where the slot's checkout is. The record of
the migrate, `run/migrate/<workspace>/<slot>.json`, is rewritten at each
step with how far it got and the steps that recover from there by hand, in
order: before the new checkout is made, move the slot's checkout back;
from then, first move back each entry that is in the new checkout (every
entry is recorded before the first is moved), or into the
`.angee-migrate-<id>-kept/<slot>/` directory when the old checkout holds it too,
then remove what was made of the new checkout, as far as it got (for a
worktree, the staging directory git made it in too, by its path), which
refuses, naming one, while it still holds any of those entries, then move
the slot's checkout back, which refuses while something is at its path;
each step is one command, which stops at its refusal; once the
manifest records the new mode, only clean-up is left (removing the old
checkout, and forgetting a jj slot's workspace only while nothing is at its
path, since jj removes the git worktree it finds at the path it recorded).
A migrate that stops, or is killed, leaves the record: until the steps are
followed and the record deleted, `workspace status` reports the slot as an
error with the steps, and `repair`, `destroy`, every slot verb, `sync-base`
and `workspace push` refuse it with cause `migrate_incomplete`. Recovery is
by hand; nothing runs the steps for you. A failure after the manifest is written leaves the slot
migrated, and the message warns of what was not cleaned up, with the
command that does it. A slot that named no mode names one afterwards, so
`sync-base` and `workspace push` walk it too.

`migrate` refuses a slot at the workspace's root, or one other slots lie
inside, since setting it aside would move them, and a slot of a `kind:
local` source. Stop what writes into the slot (its services) first: a write
during the migrate may land in either checkout.

### Workspace preflight

```sh
angee workspace preflight --template <ref> [--input k=v] [--name <name>] [--ttl 1h]
```

Validates the inputs against the resolved template's `_angee.inputs`
declarations without rendering anything. Useful for surfacing
validation failures earlier in a UI.

### GitOps topology

```sh
angee gitops topology [--with-commits N]
```

Prints the cross-source × workspace-slot topology snapshot. Pass
`--with-commits N` to include up to N recent commits per git source.
Subscriptions (`onGitOpsTopologyChange`) remain GraphQL-only — REST
has no native pubsub.

### Template introspection

```sh
angee template list [--json]
angee template get <ref> [--json]
```

Walks `<root>/.templates/<kind>/<name>` and
`<root>/templates/<kind>/<name>`, listing every discoverable Copier
template plus its input schema.

`template get` accepts `stacks/`, `workspaces/`, and `services/` refs. Its text
output lists inputs in template question order, followed by metadata-only
inputs sorted by name:

```text
ref     stacks/dev
kind    stack
name    dev
path    /abs/path
inputs
  project_name   str  default "app"
      Machine name of the project host; also the chained project's name.
  runtime_mode   str  default "process"  choices: process | docker
      Run framework application services as local processes or Docker containers.
  api_key        str  required  secret
  operator_port  int  generated  read-only
```

Inputs may also show `multiselect`, `immutable`, and a separate `when:` line.
Secret defaults appear as `default set`. Dynamic choices appear as
`choices: <expression>`. A question whose `when` condition is false, given the
answers before it, is not prompted and takes its default; `validator`
expressions are not evaluated by these prompts. `--json` returns the complete
descriptor, including labels, placeholders, and raw expressions, for clients
building forms.

### Connection tokens

```sh
angee --operator <url> token mint <actor> [--ttl 30m]
```

Mints an HS256 JWT scoped to `<actor>`. Requires an admin-bearer-
authenticated operator URL — the CLI does not access the operator's
JWT signing material locally.

## Secrets

```sh
angee secret list                       # alias: ls
angee secret get <name>                 # metadata only
angee secret reveal <name>              # prints the value
angee secret set <name> --value=v       # or --stdin
angee secret delete <name>
```

`list` returns only declared secrets (entries in `stack.secrets`).
`set`/`delete`/`get` accept any valid name (declared or not). Names must
match `^[A-Za-z0-9._-]{1,256}$`.

The same operations are reachable over REST and GraphQL — see
[Operator API](/operator/api).

## Files

Read and write files inside a stack source (e.g. edit a workspace's
`settings.yaml` through the operator rather than by hand):

```sh
angee file get <path> --source <name>                       # prints file content
angee file set <path> --source <name> --content "…"         # write a literal
angee file set <path> --source <name> --file ./local.yaml   # write from a local file
angee file set <path> --source <name> --stdin               # write from stdin
angee file set <path> --source <name> --content "…" --etag <etag>  # compare-and-set
```

`--source` is required; `path` is relative to the source root (traversal and
symlink-escape are rejected) and content is UTF-8 text within a 1 MiB cap.
`get` returns the current `etag`; pass it back to `set --etag` as a
compare-and-set precondition — a stale value is a conflict. The same
operations are reachable over REST (`GET`/`PUT /files`) and GraphQL
(`file` / `fileWrite`) — see [Operator API](/operator/api).

## Operator

```sh
angee operator [--root root] [--bind address] [--port port] [--token token]
angee --operator http://127.0.0.1:9000 status
```

Non-loopback binds require `--token`. Remote CLI mode uses the REST operator
API for supported operations.
