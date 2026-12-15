# Manifest

Angee reads one manifest at `$ANGEE_ROOT/angee.yaml`.

Editor schema:

```yaml
# yaml-language-server: $schema=https://docs.angee.ai/angee.schema.json
```

The checked-in schema lives at `docs/public/angee.schema.json` and is
refreshed with `make schema`. A field-by-field reference is available at
[Manifest schema reference](/cli/manifest-schema). The schema is
intentionally a completion/type aid; runtime validation in
`internal/manifest` remains authoritative for cross-field rules such as
local services requiring `command` and container services requiring
`image` or `build`.

Minimal shape:

```yaml
version: 1
kind: stack
name: example

services:
  web:
    runtime: container
    image: nginx:alpine
    ports:
      - "8080:80"
```

## Top-Level Fields

```yaml
version: 1
kind: stack
name: example
template: {}
operator: {}
secrets_backend: {}
ingress: {}
secrets: {}
ports: {}
volumes: {}
vcs: git
sources: {}
workspaces: {}
services: {}
jobs: {}
port_leases: {}
```

`version`, `kind`, and `name` are required. Empty maps are accepted.
`vcs` (`git`, the default, or `jj`) is the version control a workspace
slot that names no `mode` is checked out with; see
[jj slots](#jj-slots).

## Operator

```yaml
operator:
  url: http://127.0.0.1:9000
  domain: operator.example.test
  token_secret: operator-token
  port_pool:
    workspace:
      range: "8100-8199"
```

`url`, `domain`, `token_secret`, and `port_pool` are used by substitutions,
workspace allocation, and operator setup.

## Secrets

Env-file backend:

```yaml
secrets_backend:
  type: env-file
  path: .env

secrets:
  django-secret-key:
    generated: true
    length: 48
  github-token:
    import: env:GITHUB_TOKEN
```

A secret the backend does not hold yet is generated (`generated: true`), or
read from the environment variable its `import: env:<NAME>` names, then stored
in the backend and reused from then on; a secret set with `angee secret set`
is never imported over. An import whose variable is unset or empty fails,
naming the variable, and stores nothing, so an empty answer at a
`read -rs` prompt is not kept as the secret.

OpenBao backend:

```yaml
secrets_backend:
  type: openbao
  address: http://127.0.0.1:8200
  mount: secret
  token: ${BAO_TOKEN}
```

Secret substitutions use `${secret.name}` in service and job fields.

## Ingress

`ingress` selects an edge backend by `type`, defaulting to `none` (today's
host-published-ports behavior). With `type: caddy`, the operator compiles a
single Caddy edge (`lucaslorentz/caddy-docker-proxy`) into the compose file,
puts routed services on a private network with **no** host-published ports, and
authenticates inbound connections at the edge.

> For the end-to-end picture — the auth model, the token kinds, WebSockets, and
> dev setup — see the [Edge Ingress & Scoped Tokens guide](./ingress.md). This
> section is the field reference.

```yaml
ingress:
  type: caddy            # none (default) | caddy
  routing: host          # host (default) | path
  tls: auto              # auto (default, Caddy HTTPS) | off (plain ws://)
  domain: agents.localhost  # base domain; defaults to operator.domain
  # aliases: [ap.example.com]  # routing: path only — more hosts for the same site
  # port: 8080            # tls: off only — host port for the plain ws:// edge (default 80)
  # image:   lucaslorentz/caddy-docker-proxy:2.9   # override the edge image
  # network: <name>_edge                            # override the private network
  # verify:  http://operator/edge/verify            # forward_auth target
```

A service opts into routing with a `route:` block instead of publishing host
ports — it is reached only through the edge:

```yaml
services:
  agent:
    runtime: container        # routing is container-only
    image: angee/agent:latest
    route:
      port: 3008              # container port the edge proxies to
      # host: agent.agents.localhost  # host mode override (default: <service>.<ingress.domain>)
      # path: /agent                  # path mode override (default: /<service>)
      # auth: forward          # forward (default) | none
```

A routed service publishes no host port and takes no lease from
`operator.port_pool` — only the edge publishes (`:443`/`:80`, or a single
plain-HTTP host port with `tls: off` — `:80` by default, `ingress.port` to
override). `route:` on a `runtime: local` service is rejected (it can't join a
Docker network). TLS terminates at the edge; backends stay plaintext on the
private network.

### Routing modes

`ingress.routing` selects how the edge matches inbound requests:

- **`host`** (default) — one subdomain per routed service:
  `wss://<service>.<ingress.domain>/`. The edge matches on the `Host` header.
  Override the subdomain per service with `route.host`. Best for production:
  one wildcard cert, clean per-service TLS, no path coupling.
- **`path`** — one shared host with a prefix per service:
  `wss://<ingress.domain>/<service>/`. The edge matches a path prefix and
  **strips** it before proxying, so the backend still sees `/`. Override the
  prefix per service with `route.path` (default `/<service>`). `routing: path`
  requires a domain (`ingress.domain` or `operator.domain`).

With `routing: path`, `ingress.aliases` lists more host names the edge serves
as the same site, with every route at the same path on each, and with
`tls: auto` a certificate for each:

```yaml
ingress:
  type: caddy
  routing: path
  domain: angee.example.com          # canonical: route URLs use it
  aliases: [ap.example.com, painkiller.example.com]
```

DNS for each alias must point at the edge. Each alias must be a host name, not
the domain, and not repeated (host names compare case-insensitively). The
application decides what to serve per `Host`; the edge only answers for it.

`route.host` and `route.path` are mutually exclusive on a single service.

`ingress.tls: off` drops the edge to plain HTTP, so URLs become `ws://…`
instead of `wss://…` and the edge publishes a single plain-HTTP host port
(`:80` by default; set `ingress.port: <n>` to bind another so parallel stacks on
one host don't all contend for `:80` — the route URL then carries it,
`ws://<host>:<n>/…`). Combined with
`routing: path` and `domain: localhost`, this is the zero-setup local dev path —
`localhost` always resolves and no local-CA cert needs trusting:

```yaml
ingress:
  type: caddy
  routing: path
  tls: off
  domain: localhost   # a freshly provisioned agent is reachable at
                      # ws://localhost/<service>/ with no DNS or cert setup
```

> **Operational note:** every container start/stop reconciles
> caddy-docker-proxy, which reloads Caddy and severs active WebSockets. Use
> short connection-token TTLs (~60 s) and client auto-reconnect, and debounce
> bursts of container events. The operator does not log request URIs, so tokens
> passed as `?token=` are not written to operator logs; short TTLs remain
> defense-in-depth.
>
> **Security note:** the edge mounts the Docker socket, a high-privilege grant
> inherent to caddy-docker-proxy. The operator must be the sole owner of the
> `ingress.verify` name on a dedicated edge network.

## Services

Container service:

```yaml
services:
  web:
    runtime: container
    image: nginx:alpine
    command: ["nginx", "-g", "daemon off;"]
    env:
      EXAMPLE: value
    ports:
      - "8080:80"
    mounts:
      - "source://app:/app"
    workdir: /app
    depends_on: [db]
```

Local service:

```yaml
services:
  api:
    runtime: local
    command: ["go", "run", "./cmd/server"]
    env:
      PORT: "${ports.api}"
    workdir: "source://app"
```

Container services require `image` or `build`. Local services require
`command` and must not set `image`.

A container mount is `<scheme>://<what>:<target>[:ro]`:
- `source://<name>[/<subpath>]` mounts a source's checkout.
- `workspace://<name>[/<subpath>]` mounts a workspace.
- `volume://<name>` mounts a declared volume.
- `bind://<host path>` mounts a host path. A relative path is relative to the
  stack root.

A read-only `bind://` mount (`:ro`) must exist: the container fails to start
with `bind source path does not exist`, rather than Docker creating an empty
root-owned directory in its place. A writable bind of a missing path is still
created, as before.

### Graceful shutdown

Set `stop_grace_period` to bound graceful shutdown before the runtime
force-stops a service. The value uses Go duration syntax, such as `30s` or
`2m`. Compose receives the duration directly. process-compose rounds it up to
whole seconds. The default is `10s`.

For a local worker that manages its own children, set `stop_parent_only`
to send the initial SIGTERM to the worker alone. This gives it time to
finish work with its children. If the parent is still running at the
deadline, process-compose sends SIGKILL to the entire process group.

```yaml
services:
  worker:
    runtime: local
    command: [worker, run]
    stop_parent_only: true
    stop_grace_period: 60s
```

Angee prefixes the quoted command with `exec` so process-compose tracks
the program's PID. If your command is a shell script, the script must
also `exec` its long-running program. If the tracked parent exits early,
process-compose cancels the deadline. Children it leaves behind receive
neither the initial SIGTERM nor a later SIGKILL. The default is `false`,
which keeps group signalling. Container services accept the field and
ignore it.

Angee manages the timeout and parent-only setting on each definition
update. Omitting `stop_parent_only` clears a previous setting, including
one made by hand. A live supervisor's shutdown command, send keys or
custom signal can override SIGTERM. Angee preserves these settings and
warns when they conflict with parent-only shutdown.

**First rollout.** Install the new CLI or operator before rendering the
field. Check `angee stack update --template --dry-run`. Stop sending work
to the workers and wait for in-flight work to finish before applying the
template and restarting the services. This first stop still uses
the old definition, typically group TERM with a 10-second grace. Verify
`parentOnly: true` and the expected `shutDownTimeout` in the supervisor's
`GET /process/info/<name>` response under `shutDownParams`.

**Rollback.** Stop sending work to the workers. With the new operator still
installed, render and apply the previous template and restart the services.
Check that the live definitions omit `parentOnly` and show the
previous timeout. Only then downgrade the operator. Older operators reject
any manifest that still contains `stop_parent_only`, even when set to `false`.

### Restart policy

`restart` says what the runtime does when a service exits:

- `on_failure` (the default) restarts it after a non-zero exit, a crash or a
  kill from outside the runtime;
- `always` restarts it after any exit;
- `no` leaves it stopped.

```yaml
services:
  worker:
    runtime: local
    command: ["celery", "-A", "app", "worker"]
    restart: always
```

Each runtime applies its own policy. Angee writes it into the generated files
and never restarts a process itself:

| `restart` | process-compose (`availability`) | Docker Compose (`restart`) |
|---|---|---|
| `on_failure` | `restart: on_failure` | `on-failure` |
| `always` | `restart: always` | `unless-stopped` |
| `no` | `restart: "no"` | `"no"` |

- **Backoff.** Angee sets none, so each runtime uses its own. process-compose
  waits a constant second before each restart. It also waits that second
  between stopping and starting a process on `angee service restart`, so a
  longer backoff would add to every restart. Docker doubles its wait from
  100 ms up to a minute. Neither limits the number of restarts.
- **Crash loops.** A local service that keeps crashing restarts about once a
  second, plus however long it runs. Its output goes to its own
  `run/logs/<name>.log`, which process-compose rotates at 10 MB, keeping three
  rotated files, so a crash loop's log stays bounded.
- **Status.** A service waiting out its backoff reads `restarting` in
  `angee status` and `angee service list`. A local service also shows the exit
  that ended its last run and its restart count, such as
  `restarting (exit 1, 3 restarts)`, and once running again, the count, such
  as `running (3 restarts)`. Docker's status reports neither for a container.
  A job or service waiting on a service the runtime keeps restarting says so
  in its reason, and `angee dev` prints it while it waits for jobs.
- **Deliberate stops.** A stop either runtime was asked for never triggers a
  restart: `angee down`, `angee service stop` and `angee service restart`, and
  for Docker also `docker kill`.
- **Fixing a crash loop.** After fixing `angee.yaml`, run
  `angee service restart <name>`: it always gives the service the compiled
  definition and restarts it. `angee service up <name>` passes a changed
  definition only to a local service caught in its restart backoff; one that
  has relaunched reads as running, so `up` leaves it on the old definition.
  A job that was waiting on the service is skipped when process-compose
  replaces it; run it again with `angee job run <job>`.
- **Readiness.** process-compose stops a local service whose readiness probe
  fails `retries` times in a row. With `always` it then restarts it, and with
  `on_failure` it does unless the service exited 0 on that stop. Docker only
  marks a failing container unhealthy.
- **Jobs** take no `restart`. They run on request, and a failed run is reported
  as failed.
- **The edge** container that serves routes restarts on failure.

A process-compose supervisor that is already running applies a changed policy
when Angee next starts or restarts the process, or after `angee down`.
Compose recreates container services whose policy changed on the next
`angee up`.

### Readiness probes

A service can declare when it is ready to accept work. Set exactly one probe
kind under `ready`:

```yaml
services:
  api:
    runtime: container
    image: example/api:latest
    ready:
      http:
        port: 8080
        path: /healthz       # default: /
      interval: 5s          # default: 5s
      timeout: 3s           # default: 3s
      retries: 12           # default: 12, minimum: 1
      start_period: 0s      # default: 0s

  database:
    runtime: container
    image: postgres:18
    ready:
      tcp:
        port: 5432

  worker:
    runtime: local
    command: ["python", "worker.py"]
    workdir: source://app
    ready:
      cmd: ["python", "manage.py", "check"]

  assets:
    runtime: local
    command: ["npm", "run", "watch"]
    workdir: source://app
    ready:
      file: dist/index.html
```

`http` succeeds when the endpoint responds successfully, `tcp` when the port
accepts a connection, `cmd` when the command exits with status 0, and `file`
when the path exists and is non-empty. Commands run inside the container or in
the local process's workdir. Relative file paths also resolve against that
workdir. Timing values use Go duration syntax, such as `500ms`, `5s`, or `1m`;
local services round them up to whole seconds because process-compose probes
count in seconds.

Container `http` probes require `wget` or `curl` in the image, and container
`tcp` probes require `nc`. Container `file` and `cmd` probes are always safe
from this image-utility caveat and are the preferred choice for minimal images.

When `after:` or `depends_on:` targets a service with `ready`, Angee waits for
the target to become healthy. A target without `ready` keeps the existing
started-only behavior. Dependencies on jobs still wait for successful job
completion. This applies to both Docker Compose and process-compose runtimes.

## Jobs

```yaml
jobs:
  migrate:
    runtime: local
    command: ["go", "test", "./..."]
    workdir: "source://app"
    depends_on: [db]
```

Jobs are run explicitly with `angee job run <name>`.

### Hold services during a job chain

Use `holds` when jobs must modify shared inputs while services are stopped:

```yaml
jobs:
  prepare:
    runtime: local
    command: ["./prepare"]
    holds: [web, worker]
  validate:
    runtime: local
    command: ["./validate"]
    depends_on: [prepare]
```

Before any selected job command runs, the operator stops the union of those
jobs' held services, once per service. Each name must identify a declared
service; duplicate names within a job are invalid. An absent local supervisor
or process is already stopped.

`angee job run prepare` runs only `prepare` and leaves its held services stopped.
Use `angee job run prepare --chained-restart` to run the downstream jobs and
then reapply the held and dependent services in dependency order, once each.
Every selected job must succeed before any selected service is reapplied. A job
cannot require a service selected for this recovery, directly or transitively:
that would require starting it before the jobs have finished.

A failed stop prevents all commands and recovery; services that stopped
successfully remain stopped. Job failure or cancellation also leaves the held
services stopped. If recovery fails after resuming a held service, the operator
stops that service again; any failure to restore a hold is reported explicitly.
Local jobs selected by a held operation run through the native isolated
foreground lifecycle; adding a job never rewrites the shared process-compose
project. The existing operation receipt retains each job's bounded, redacted
output, exit code when available, status and pre-run native generation. Status,
logs and prerequisite checks use that attempt until a newer native job generation
exists. Ordinary supervisor-backed runs keep their native behavior.

`job logs` reads isolated output from the durable receipt, including after an
operator restart. `--follow` waits for the selected attempt's buffered output;
it closes after that attempt ends. Local full log files remain at their declared
`run/logs/<name>.log` paths. Failed or interrupted attempts cannot satisfy a
later job's prerequisites.

Recovery only applies already loaded local services. Adding a new service while
holds are active fails explicitly: process-compose's whole-project registration
can relaunch other stopped services. Load declared services through an ordinary
supervisor restart before retrying the job chain. Any held services already
resumed before this refusal are stopped again. Ordinary startup still uses the
native `up` lifecycle.

Operation service nodes report `held stopped`, a failed stop, or a successful
resume through their existing status and message fields, including partial
stop outcomes. A successful plain run can therefore contain a successful
service node whose outcome is `held stopped`, rather than a restart.

## Sources

Implemented source kinds:

```yaml
sources:
  app:
    kind: local
    path: ..

  library:
    kind: git
    repo: https://github.com/example/library.git
    default_ref: main
    cache_path: sources/library
```

Git commands use the host git environment: the ssh agent, keys and credential
helpers of the user who runs angee, or of the operator's container. A source
that names [a key of its own](#a-key-of-its-own) uses that key instead.

### A slot in every workspace

`slot: true` marks a source that workspaces check out without their template
naming it:

```yaml
sources:
  angee-arp:
    kind: git
    repo: https://github.com/ang-ee/angee-arp.git
    default_ref: main
    slot: true
```

A workspace whose template declares a slot prototype
([`_angee.source_slot`](./templates.md#a-slot-per-marked-source)) gets one slot
per marked source, beside the slots the template declares itself. The slot is
named after the source and checked out at that subpath
(`workspaces/<workspace>/angee-arp`), in the mode and on the branch the
prototype gives. A template without the prototype ignores the mark.

The slots are cut when the workspace is created: by `angee workspace create`,
or on the first `angee up` or `angee dev` for a workspace the stack declares.
A source marked afterwards is not added to workspaces that already exist.

A stack template renders such sources from its `repositories` and
`extra_sources` inputs, which `angee init --repository` and `--extra-source`
fill ([Repositories as inputs](./templates.md#repositories-as-inputs)).

### A key of its own

A private repository reached over ssh can have its own key, such as a GitHub
deploy key, held in a stack secret:

```yaml
sources:
  angee-omelas:
    kind: git
    repo: git@github.com:phro-gg/angee-omelas.git   # the plain URL, no host alias
    default_ref: main
    auth:
      ssh_key_secret: deploy-key-angee-omelas

secrets:
  deploy-key-angee-omelas:
    required: true
```

```sh
angee secret set deploy-key-angee-omelas --stdin < ~/keys/omelas
```

Every git and jj command angee runs for that source then reaches its remotes
with that key and no other: cloning and fetching its cache, `source pull` and
`source push`, and cutting, fetching, pulling, pushing, publishing and
syncing the workspace slots cut from it. Each command runs with

```text
GIT_SSH_COMMAND="ssh -F /dev/null -o IdentityFile=<root>/run/ssh/<source> -o IdentitiesOnly=yes -o BatchMode=yes -o 'UserKnownHostsFile=<root>/run/ssh/known_hosts ~/.ssh/known_hosts' -o StrictHostKeyChecking=accept-new"
```

where `<root>` is the stack root. A path that holds a space or another
character the shell or ssh would read is quoted for both.

- **`IdentitiesOnly`** is why two private repositories on one host need no
  `~/.ssh/config` aliases. A host accepts the first key it knows, and GitHub
  then refuses the repository when that key is another repository's deploy
  key. With it, ssh offers the source's own key, and not the agent's.
- **`-F /dev/null`** keeps ssh from reading the user's and the system's ssh
  configuration, whose `IdentityFile` lines for the host would be offered as
  well. Nothing else of that configuration applies to a keyed source either:
  no `Host` alias, `Port`, `HostName` or `ProxyJump`. Name the real host in
  the source's URL, and a port there too (`ssh://git@host:2222/owner/name.git`).
- **`IdentityFile`**, not `-i`, names the key: ssh drops an `-i` whose file is
  missing and offers the user's default keys instead, which would lift the
  pin without a word. A missing `IdentityFile` fails the authentication.
- **The key file** `run/ssh/<source>` is a copy of the secret, written with
  mode `0600` in a directory of mode `0700`, with the final newline ssh
  requires. angee writes it before it reaches the source's remote, and
  rewrites it only when the secret has changed, so a key set again with
  `angee secret set` is used from the next fetch on. The stack root is at the
  same path for the CLI and for the operator's container, so both use the
  same file. A source name that is no plain file name is escaped as a URL
  path segment is (`team/app` is `team%2Fapp`). A bring-up removes the key
  files no source has any more, and a key file whose secret was deleted goes
  at the next operation that asks for it.
- **Host keys** are looked up in the stack's own `run/ssh/known_hosts` and
  then in the user's `~/.ssh/known_hosts`, so a host you have verified is not
  trusted anew. A host neither file has is trusted on first use and recorded
  in the stack's file (`accept-new`); a host whose key has changed is
  refused.
- **A key that is not set** stops what needs the source's remote before git
  runs, with code `PRECONDITION_FAILED` and cause `source_key_missing`,
  naming the source and the secret: cloning the source's cache (on
  `angee up`, before any source is cloned), `source fetch`, `pull` and
  `push`, a slot's fetch, pull, push, publish and sync-base, and cutting a
  clone slot. Where a refresh is best effort, it is skipped with a warning
  instead, as a refresh that fails is: a bring-up, and the cutting of a
  worktree or jj slot, go on from the cache the source has. A stack
  therefore comes up again without its keys.
- **The key is angee's alone.** It is not one of the secrets the stack's
  services and jobs are made with: `${secret.<name>}` of it does not compile,
  it is not written to `run/secrets.env`, and with the env-file backend,
  whose file holds every secret, the runtimes (docker compose, and
  process-compose with the processes it starts) read `run/runtime.env`, a
  copy of that file without the keys. process-compose, which would also load
  the stack root's `.env` by itself, is told not to for every env file
  angee writes under `run/` (`PC_DISABLE_DOTENV=1`), so a copy that cannot be
  written leaves its processes without secrets rather than with the keys.
  `required: true` on the key's secret is not enforced when the stack is
  compiled, only where the key is needed.
- Only a key named by `ssh_key_secret` is withheld. When a key is rotated to
  another secret, or its source loses `auth`, delete the old secret
  (`angee secret delete <name>`); otherwise it is an ordinary secret again
  and reaches the runtimes.
- The secret is read as the stack's other secrets are. Prefer
  `angee secret set <name> --stdin`: an `import: env:NAME` works, but the
  variable then also sits in the environment of the process that runs
  angee, which its runtimes inherit. It cannot be declared `generated`, which
  the manifest refuses: a random string is no key. It holds the private key
  as its file has it, and the key must have no passphrase, since ssh runs
  without a prompt (`BatchMode`).

A source without `auth` is unchanged. `auth.ssh_key_secret` is for a git
source one of whose remotes is reached over ssh (`git@host:path` or
`ssh://…`): anywhere else the key would never be used, and the manifest
refuses it. Each key file is named after its source, so the name of a source
that has a key cannot start with `known_hosts`, and two such sources cannot
differ only in case. `auth.token_secret` is reserved and not read yet.

### Remotes

`repo` declares one remote, `origin`. A git source with more than one remote
lists them under `remotes` instead; setting both is an error:

```yaml
sources:
  app:
    kind: git
    remotes:
      origin: git@github.com:me/app.git        # a bare URL
      upstream:
        url: https://github.com/acme/app.git
        canonical: true                        # fetch-only
      staging:
        url: git@example.com:acme/app.git
        branches: ["release/*"]
    push_default: origin
    default_ref: main
```

- **`canonical`** marks the remote the project lives in. The cache is cloned
  from it, under its own name, and git is set up so that nothing can push to
  it: its push URL becomes `angee-fetch-only://<name>`, a scheme no git
  remote helper serves, and every push to it fails. At most one remote is
  canonical.
- **The clone remote** is the canonical remote, else `origin`, else the only
  remote. A source with several remotes where none qualifies is an error.
- **`push_default`** names the remote a push goes to when the branch names
  no `pushRemote`. It becomes the cache's (and a clone slot's)
  `remote.pushDefault`, so plain `git push` and
  `angee workspace source publish` without `--remote` both follow it. It
  must be declared, and cannot be the canonical remote.
- **`branches`** lists the branch patterns a publish to that remote may
  create or update, in `path.Match` syntax, where `*` does not match across
  a `/`: `feature/*` matches `feature/x` but not `feature/x/y`. Publishing a
  branch that matches none of them is refused before anything changes. The
  patterns apply to a publish to a declared remote; a remote added to the
  cache by hand has none. The canonical remote takes none, since nothing is
  published to it: a publish to it is refused before anything changes, and
  git's push block refuses any push to it made outside angee.
- Remote names start with a letter or digit and hold only letters, digits,
  `.`, `_` and `-`, and no two differ only in case.
- A URL under `remotes` is a URL, an `host:path` address or an absolute
  path, never a relative path. No URL, `repo` included, may hold a control
  character or start or end with a space.

**The base.** A slot's base ref (its `ref`, else the source's `default_ref`)
is read from, in order: the remote branch git has the local branch of that
name track, the clone remote's branch, then the other remotes' branches by
remote name. For `repo:` that is `origin`'s, unless the local branch tracks
another remote. The same base is used for a new worktree slot's start, for
status counts and for `sync-base`. A base no remote has as a branch, such
as a tag, a commit or a branch only the cache holds, is read as the cache
has it. The cache's own branch of a name a remote has is never the base:
only `source pull` moves it, so after the remote's history is rewritten it
can hold commits the remote no longer has. When it holds commits the base
does not, the slot is still cut at the base, as the source's fetch just
brought it, with a warning that names both and their commits:
merge the cache's branch into the slot if the slot needs them, or point the
branch at the base in the cache. The warning is in the output of the command
that cuts the slot, or in the operator's log when the operator cuts it (for
an `ANGEE_OPERATOR_URL` client or the UI). A jj slot starts the same way
(below).

### How the cache follows the manifest

A missing cache is cloned from the clone remote, named as in the manifest
whatever git's `clone.defaultRemoteName` says, into a staging directory beside
the cache path. It is given every other declared remote, the canonical push
block and the push default there, and only then moved to the cache path, so
nothing can use it while it could still push to the canonical remote. Its
permissions are those of a plain `git clone`.

- A `cache_path` that is a symlink is cloned into the symlink's target.
- A `cache_path` that is an existing empty directory (a mount point, say) is
  cloned in place, as `git clone` does, and configured right after. For that
  short moment the canonical remote is not yet blocked.
- A path that holds anything other than a git checkout is refused.
- The directory that holds `cache_path` must be writable, for the cache's
  lock file (below). To bind-mount a cache into a container, mount its parent
  directory rather than the cache alone.

A clone slot (`mode: clone`, or a git slot with no `mode`) is set up the same
way, since it is a repository of its own. Worktree slots share the cache's
config.

A cache can be shared by several stacks, so angee holds a lock file beside
it, `.<name>.angee.lock` (beside the target of a symlinked `cache_path`),
while it changes the cache's worktree registrations or talks to its remotes:
cloning or fetching the cache, `source pull` and `source push`, and adding or
pruning workspace worktrees. A stack or the CLI that finds the lock held
warns that another angee process is changing the cache and waits, up to
`ANGEE_LOCK_TIMEOUT` when that is set. The verbs on a workspace slot (fetch,
pull, push, sync-base, merge, rebase, publish) take no lock: git keeps each
ref update whole, and they never prune registrations.

When the cache already exists, `angee source fetch` and `angee source pull`
first reconcile it with the declared remotes, logging a warning for each
change, so an edited remote takes effect:

- each declared remote's URL, added when the remote is missing;
- under `remotes`, the canonical remote's push block, which a remote declared
  without `canonical` loses;
- `remote.pushDefault`, when `push_default` is set;
- under `remotes`, after the fetch, the branch `default_ref` tracks: it is
  set to the clone remote's, as a fresh clone has it. A cache cloned under
  `repo:` tracks `origin`, which `remotes` may now name a fork.

A remote with several URLs is refused rather than rewritten. Stack bring-up,
`angee workspace create` and `angee workspace repair` change nothing and
only warn about each difference, because a `cache_path` can be shared by
several stacks or be your own clone. A source declared with `repo` never
reads or changes push URLs or tracking, so it cannot lift a block another
stack sharing the cache set. Remotes the manifest does not declare are never
read or changed, and one it stops declaring stays in the cache. A relative
`repo` path is not compared.

A clone slot is configured only when it is created. `angee workspace status`
and `angee workspace repair` compare it with the declared remotes whenever
they read it, and warn about each difference, such as a remote marked
canonical since. They change nothing, so the warning says to use git in the
slot, and it repeats on every read until the slot is fixed. A slot without
its own `.git` is not compared.

## Workspaces

Workspace records are usually written by `angee workspace create`.

```yaml
workspaces:
  fix-123:
    template: workspaces/pr
    inputs:
      branch: fix-123
    sources:
      app:
        source: app
        mode: worktree
        branch: fix-123
        ref: main
        subpath: app
    ttl: 24h
    ttl_expires_at: 2026-05-10T12:00:00Z
```

TTL values are stored and surfaced by status commands.

Each entry under a workspace's `sources` records how one source was
materialized into the workspace. `mode` is `worktree` (a git worktree of the
source's shared cache), `clone` (a standalone clone) or `jj` (a jj workspace
of the cache, see [jj slots](#jj-slots)). Omitted, the slot's `vcs` decides,
else the stack's: under `jj` the slot is a jj slot; under `git` a git source
is cloned and a local source is linked. A local source is linked under any
mode but `jj`. Any other value of either is rejected when the manifest is
loaded. `angee workspace create` records `vcs` on every slot that names no
mode, set to the stack's `vcs` (`git` when it names none), so changing the
stack's `vcs` later changes only the slots of workspaces created after it.
angee v0.25.0 and earlier refuse a manifest that holds a slot's `vcs`, so
every angee that reads the stack must be newer. A worktree source is cut on
`branch`. Without a branch it starts on a detached HEAD at `ref` and
gets its branch when it is published (see
[workspace commands](./commands.md)).

### jj slots

A jj slot is a [jj](https://jj-vcs.github.io/jj/) workspace of its source's
primary, made in place at the slot's path. For a git source the primary is
its cache, which angee colocates with jj (`jj git init --git-repo`) the
first time a jj slot needs it; git keeps working there and in the cache's
git worktree slots, so one stack can mix git and jj slots of one source. For
a `kind: local` source the primary is the local store, which must already be
a jj repository: angee never makes one.

```yaml
vcs: jj               # slots with no mode are jj slots
workspaces:
  fix-123:
    template: workspaces/src
    sources:
      app:
        source: app   # no mode: a jj slot under vcs: jj
        vcs: jj       # recorded by create, so the slot stays a jj slot
        ref: main
      tree:
        source: app
        mode: worktree
        branch: fix-123
```

- **Colocated.** A slot of a primary that has a `.git` (a cache always has
  one) is colocated: it has a `.git` of its own, so git reads it too, on a
  detached HEAD. A slot of a local store without one has none.
- **Where it starts.** On the bookmark named by the slot's `branch` when the
  primary has it, else at the base: `ref` (or the source's `default_ref`) on
  the source's clone remote (`main@origin`), else the local bookmark. A jj
  slot needs a base. No bookmark or branch is created for it. A local
  bookmark that holds commits the remote one does not is left out, with the
  same warning as for a worktree slot. A worktree slot looks first at the
  remote branch the cache's branch tracks, and then on the other remotes; a
  jj slot looks only on the clone remote. The two start at the same commit
  once the cache's branch tracks the clone remote, as a fresh clone's does
  and as `source fetch` and `source pull` set it (bring-up and create only
  warn while it tracks another). A base only another remote has is refused
  for a jj slot.
- **Its name.** The jj workspace is named `<stack>--<workspace>`, with
  `--<slot>` added when a workspace has several jj slots of one primary. The
  name is computed from the manifest, never stored, so none of the stack,
  workspace or slot names may be empty, hold `--`, or start or end with `-`.
  Renaming a stack that has jj slots leaves their workspaces under the old
  names.
- **A name already taken.** When the primary already has a workspace of
  that name that this stack's manifest does not account for, such as one of
  another stack with the same name that shares the cache, the create is
  refused as a conflict naming it, and nothing is forgotten. A slot whose
  directory is gone is added again under its name when jj recorded the name
  at the slot's own path, or nothing else is at the path it recorded; for a
  cache outside the stack root (symlinks resolved), where that other path
  may be another stack's out of angee's sight, the conflict says to forget
  the name with `jj workspace forget` instead. Destroy forgets only the
  workspace the slot's own checkout is, or that jj recorded at its path.
  Removing a jj slot drops only that slot's git worktree registration,
  never pruning the cache's others.
- **Requirements.** jj with `jj workspace add --colocate` (a current build,
  such as `brew install --HEAD jj`), git 2.48 or later, since jj's add sets
  `extensions.relativeWorktrees` on the cache, and not Windows. A create
  checks them before any slot is cut, and `angee doctor` reports them.
- **Containers.** A slot's `.git` and `.jj` lead to the primary by path. A
  cache inside the stack root is reachable wherever the stack is; one
  outside it (an absolute `cache_path`) must already exist where angee runs,
  so an operator in a container must mount it at the same path. Otherwise
  the create is refused naming the path, rather than cloning a cache only
  the container sees. The primary's lock file, `.<name>.angee.lock`, is
  written beside a local store too.
- **What angee does with one.** `workspace create`, `status`, `git`,
  `repair` and `destroy` handle jj slots: status reads them through jj,
  which snapshots the working copy first, so an edit no jj command has
  recorded yet counts as uncommitted, and a jj slot is never
  `branch-mismatch`. `workspace sync-base` and `workspace source rebase`
  rebase a jj slot onto its base; `workspace source publish`, `push` and
  `workspace push` publish its commits under the slot's `branch`, to the
  remote git pushes that branch to (the source's `push_default` decides, as
  for git slots, unless a publish to another remote recorded that one for
  the branch, which it does in a source cache and never in a `kind: local`
  store); `merge`, `fetch` and `diff` run on it too, and `workspace source
  migrate` makes a git worktree of it, or of a worktree a jj slot. `workspace push`
  leaves a jj slot of a `kind: local` store to its own publish. Only `workspace
  source pull` is refused: jj takes in a base by rebasing onto it (see
  [workspace commands](./commands.md#jj-slots)). The verbs that walk a whole
  workspace (`sync-base`, `workspace push`) act only on slots that name a
  mode, so a slot that `vcs: jj` alone makes a jj slot, such as a work-state
  `.work`, is left to the per-slot verbs.
- **Not supported.** angee never makes a jj slot sparse, so files outside
  sparse patterns are not looked at. jj does not record a repository nested
  in a slot (a `git clone` into it, say), so status reads such a slot clean;
  `workspace destroy` refuses it until the nested repository is gone.

A slot that names no mode keeps the `vcs` create recorded on it, whatever
the stack's `vcs` says later: a jj slot stays one, read through jj, and its
destroy forgets its jj workspace; a clone stays a clone. To move an existing
slot between a git worktree and a jj slot, use
[`angee workspace source migrate`](./commands.md#migrating-a-slot), which
records the slot's new `mode`. A slot recorded before angee recorded `vcs` on
it (a workspace created with v0.25.0 or earlier) follows the stack's `vcs`,
existing ones included: before changing the stack's `vcs`, give such a slot
the `vcs` or `mode` it was created with.

### Workspace defaults

`workspace_defaults` carries stack-level input defaults for every workspace
cut from one template. The map is keyed by template ref the way
`angee workspace create --template` resolves it (`workspaces/src`; the bare
name `src` is accepted). Inputs layer lowest to highest: the template's
`_angee.inputs` defaults, the stack's `workspace_defaults`, a declared
workspace's `inputs`, then the request's `--input` values. An explicit empty
`--input key=` still wins over a stack default.

```yaml
workspace_defaults:
  workspaces/src:
    inputs:
      work_state_source: work-angee
```

`angee workspace preflight --template src` reports the effective inputs and
lists the stack's contribution under `stack_defaults`.

## Substitutions

Supported namespaces include:

```text
${secret.name}
${service.name.host}
${service.name.port}
${service.name.url}
${ports.name}
${alloc.pool}
${workspace.name.path}
${source.name.path}
${persist.name}
${operator.url}
${operator.domain}
${inputs.name}
${name}
```

Supported filters include `slug`, `lower`, `upper`, `local_part`,
`truncate(n)`, `default(value)`, `required(message)`, `b64encode`, and
`replace(old,new)`.

A missing job input is optional only with an explicit leading default, such as
`${inputs.action | default('run')}` or `${inputs.value | default('')}`. Present
empty strings keep the filter's existing fallback behavior; strings such as
`false` and `0` remain values. Missing inputs without a leading default, secrets,
and other namespaces still fail instead of silently supplying a value.
