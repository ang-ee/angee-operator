# Templates

Angee templates are how a *shape* of deployment is declared once and
re-used, rendered with [copier-go](https://github.com/ang-ee/copier-go).
The operator renders three kinds:

- **Stack template** (`kind: stack`) — produces an `angee.yaml` (and
  generated runtime files) for a runnable Stack root. Stack templates come
  in two flavours matching the
  [two layouts](/operator/concepts#two-stack-layouts): the **dev** flavour
  renders the framework-dev stack — the project host at the Stack root with
  the framework repos as `git` Sources and a `src` Workspace (plain
  `angee init`); the **local** flavour (local / staging / prod) renders a
  self-contained docker-compose root (`angee stack init`).
- **Workspace template** (`kind: workspace`) — produces a workspace tree
  under `$ANGEE_ROOT/workspaces/<name>` and may declare Sources to
  materialize. It renders no Stack (see
  [Workspaces and stacks](#workspaces-and-stacks)).
- **Service template** (`kind: service`) — produces one Service
  definition (see [Service templates](#service-templates)).

A fourth kind, **project** (`kind: project`), belongs to the Host rather
than the operator: it scaffolds the application repository a Stack runs as
a Source (for the default Host, a Django + React project — see the
[Host glossary](/guide/glossary)). It is rendered by copier / the
framework, not `angee stack init`; the operator lists it but does not
render it.

Every kind is *abstract*: it only declares which Services to run, which
Sources to materialize, and which inputs the user supplies. Rendering
produces a Stack root, a Workspace directory, a Service, or a project repo
the engine can operate on. A template must contain `copier.yml` with Angee
metadata under `_angee`.

Angee's stateful reconciliation preserves Copier templates with
`_preserve_symlinks: true`: it treats each rendered symlink as a first-class
entry, fingerprinting it by its link target and applying it through a rooted
symlink write, so layered and dry-run writes stay safe. Symlink *parents* are
governed separately: existing workspace links for declared local Sources have
their resolved target verified before Angee reads or writes through them, and an
undeclared symlink parent is rejected.

## Kinds

```yaml
_angee:
  kind: stack
  name: dev
```

```yaml
_angee:
  kind: workspace
  name: pr
```

`angee stack init <template>` resolves stack templates.
`angee workspace create <name> --template <template>` resolves workspace
templates.

## Template References

A template reference (`angee init --template`, `angee stack init
<template>`, `angee workspace create --template`, `angee service create
--template`) takes one of these forms. The examples are stack refs; a
workspace ref uses `workspaces/` and a service ref `services/`.

| Form | Example | Resolves to |
| --- | --- | --- |
| `<name>` | `dev` | `stacks/dev`, from the [local search paths](#local-resolution), then the template registry. |
| `<kind>/<name>` | `stacks/dev` | The same, with the kind spelled out. The kind must be the one the command renders: `angee init --template workspaces/dev-pr` is refused. |
| `<repo>//<path>` | `ang-ee/angee-django//templates/stacks/dev`, `git@github.com:acme/angee-shop.git//templates/stacks/dev` | The template at `<path>` in that repository. The double slash separates the repository from the path. |
| any of the above + `@<ref>` | `dev@main`, `ang-ee/angee-django//templates/stacks/dev@v0.3.0` | The same template at a branch, tag or full commit ID of the registry (or of `<repo>`). A pinned ref skips the local search. |
| Absolute path | `/home/me/templates/stacks/dev` | That template directory, used as is. |
| GitHub URL | `https://github.com/ang-ee/angee-django/tree/main/templates/stacks/dev` | The template path in that repository, at the branch in `/tree/<ref>/` or `?ref=<ref>`, or the default branch when neither is given. |

A 40- or 64-digit hexadecimal ref always pins that exact commit. The same
syntax applies to a source repository's `default_ref`.

`<repo>` is read as [`--repository`](#repositories-as-inputs) reads a
repository, and cloned over the transport it is written with: a GitHub
`owner/name` over https (`https://github.com/owner/name.git`), the scp-like
`git@github.com:owner/name.git` over ssh with your own key, and a URL with a
scheme (`ssh://…`, `https://gitlab.example.com/group/name.git`) as written.
So a private repository that your ssh key reaches and https does not is
named by its ssh remote. The scp-like form must name its user
(`git@host:…`), since `gh:owner/name` is Copier's shorthand, which angee
does not take. The ref follows the path, not the repository:
`<repo>//<path>@<ref>`.

A template is what a stack runs, so its repository is reached over https,
ssh or a local path (an absolute path or `file://`); a plaintext transport
(`http://`, `git://`) is refused. A stack records the ref it was made from
(see [The template a stack records](#the-template-a-stack-records)), so a ref
that carries a credential is refused in every form, before anything is
cloned: a password or a user in an https URL, a GitHub URL included, and a
query or fragment (other than a GitHub URL's `?ref=`). `ANGEE_TEMPLATE_REGISTRY`
is read the same way: an `owner/name`, an ssh remote such as
`git@github.com:acme/templates.git` or an https URL, with no credential and
no `@<ref>`, or an absolute local path, taken as written.

A relative path such as `./templates/stacks/dev` is not a template
reference: name the template (`stacks/dev`) or pass an absolute path. A name
may not hold a `..` element (`stacks/../x`), which would climb out of the
search paths. An
`@<ref>` pin cannot contain `/`; for a branch such as `feature/x`, use a
GitHub URL with `?ref=feature/x`. A reference that matches none of these
forms, or names another kind, fails with a message listing them.

## Local Resolution

For a short name like `dev`, stack resolution looks for `stacks/dev`. Workspace
resolution looks for `workspaces/dev`.

Current local search includes:

```text
$ANGEE_ROOT/.templates/<kind>/<name>
$ANGEE_ROOT/templates/<kind>/<name>
$ANGEE_ROOT/<kind>/<name>
$ANGEE_ROOT/<name>
ancestor/.templates/<kind>/<name>
$PWD/.templates/<kind>/<name>
$PWD/templates/<kind>/<name>
ancestor-of-PWD/.templates/<kind>/<name>
```

`<kind>` is `stacks`, `workspaces`, or `services`.

`angee init` resolves `stacks/dev` from the local search paths first, then
from the template registry —
[`ang-ee/angee-django`](https://github.com/ang-ee/angee-django) by
default; `ANGEE_TEMPLATE_REGISTRY` overrides it with another repository
(URL, `owner/repo`, or an absolute local path).

## Remote Resolution

HTTP(S) GitHub URLs are supported. The URL must include owner, repo, and a
template path.

```sh
angee stack init https://github.com/example/templates/tree/main/.templates/stacks/dev
angee workspace create fix-issue-123 --template https://github.com/example/templates/tree/main/.templates/workspaces/pr
```

The resolver clones the repository into the user cache, checks out the
requested branch or `?ref=`, and renders the template path.

## Questions and inputs

Every top-level key of `copier.yml` that is not prefixed with `_` is a
question. Angee reads the question metadata into the template descriptor
(`angee template get <ref>`, `GET /templates/{ref}`, GraphQL `templates`)
and drives its input form from it, so what you declare is what the user
sees:

```yaml
runtime_mode:
  type: str
  default: process
  choices: [process, docker]
  help: Run framework application services as local processes or Docker containers.

api_key:
  type: str
  secret: true
  help: Anthropic API key; stored in the stack's secret backend.

seed_users:
  type: str
  multiselect: true
  choices:
    Admin account: admin
    Demo tenant: demo
  help: Fixtures to load on first provision.
```

| Field | Effect in the form |
| --- | --- |
| Declaration order | Questions are asked in `copier.yml` order; put the decisions a user must make first and image pins last. |
| `help` | Shown under the input; keep it to one or two sentences. |
| `default` | Pre-filled value, shown as `(default)` until changed. |
| `choices` | Rendered as a list (a filterable one above eight entries); values are validated in every mode, including `--input` and `--yes`. The mapping form (`Label: value`) shows the label and stores the value. A Jinja string is kept as an expression and falls back to free text. |
| `multiselect: true` | Multiple choices; the stored value is a JSON array string such as `["admin","demo"]`. |
| `type: bool` | A Yes/No toggle; `yes`/`no`/`y`/`n`/`true`/`false` are accepted from flags and answers files. |
| `type: int` | Validated as an integer. |
| `type: path` | Free text; the value is rewritten relative to the stack root as described under [Local Resolution](#local-resolution). A leading `~` (`~` or `~/…`) expands to the home of the user running the render, and that absolute path is what the answers record, so a later render elsewhere reuses it. A value passed to `stack init` or `stack update --template` (`--input`, `--answers`, or a field changed in `-i`) is read relative to the directory copier renders into: the one `ANGEE_ROOT` is relative to, which holds the answers file (the project directory for a `.angee` or a `deploy/.angee` stack). `stack update --template` replays a recorded answer as it is, since it is already relative to the stack root, and so it keeps a value passed equal to the recorded one; it rewrites only other values passed on the update and the default of a question added since. The `-i` form therefore shows a recorded path relative to the stack root, but reads an edited one relative to the directory holding the answers file. |
| `secret: true` | Masked while typing and in the summary; never written to the answers file, so it is asked again on re-render. |
| `placeholder` | Hint shown while the input is empty. |
| `required: true` (in `_angee.inputs`) | The form refuses an empty value; non-interactive runs name the `--input` flag to pass. |
| `when` | A question whose condition is false, given the answers before it, is not asked: the form hides it, line prompts skip it, and it takes its default. A value passed for it is not validated, since copier ignores it too. copier-go evaluates the condition, so it means what it means at render time. |
| `validator` | Not evaluated by the form; the render runs it on every answer it uses, inputs and defaults alike, as copier does. A failing validator, a value outside `choices`, or a required question with neither an input nor a default fails the render with code `INVALID_INPUT` and copier's message naming the question. |

angee passes copier the inputs you give, plus generated values and the path
inputs it rewrites, but not a template's plain defaults. copier works those out
itself: it renders a templated default (`default: "{{ name|lower }}"`), and on
`stack update --template` it keeps an answer recorded last time.

`_angee.inputs` declares metadata-only inputs (`generated`, `immutable`,
`required`) that are not questions; they appear read-only in the form.
When the same name is declared as a question and under `_angee.inputs`,
the question wins.

### Repositories as inputs

A stack template can take the repositories a stack is made of as inputs,
instead of naming them. It declares one or both of two list inputs as
`type: json` questions and loops over their entries:

```yaml
# copier.yml
repositories:
  type: json
  default: "[]"
  help: Repositories whose addons the stack runs.
extra_sources:
  type: json
  default: "[]"
  help: Repositories the stack only checks out.
```

```jinja
# template/angee.yaml.jinja
sources:
{% for repository in repositories %}  {{ repository.name }}:
    kind: git
    repo: {{ repository.repo|to_json }}
    default_ref: {{ repository.ref|default:"main"|to_json }}
    slot: true
{% if repository.ssh %}    auth:
      ssh_key_secret: deploy-key-{{ repository.name }}
{% endif %}{% endfor %}
```

`angee init`, `angee stack init` and `angee stack update --template` fill
them with `--repository <repo>[@<ref>]` and `--extra-source <repo>[@<ref>]`,
both repeatable. A flag is sugar for `--input <name>=<JSON array>`: the two
cannot be given for the same input, and a flag whose input the template does
not declare is refused. What the two lists mean is the template's: angee
reads both the same way.

`<repo>` is one of, in the order tried:

| Form | Example | Cloned from |
| --- | --- | --- |
| A URL with a scheme | `https://gitlab.example.com/group/addons.git`, `ssh://git@host/owner/name.git` | the URL |
| The scp-like form | `git@github.com:ang-ee/angee-arp.git` | the URL |
| An absolute path | `/srv/git/addons.git` | the path |
| A GitHub `owner/name` | `ang-ee/angee-arp` | `https://github.com/ang-ee/angee-arp.git` |

`@<ref>` is what follows the first `@` of the repository's path, so a ref
may hold a `/`: `ang-ee/angee-arp@feature/arp-ap`. (A template ref's own
`@<pin>` takes no `/`.) The `@` of `git@host:…` is the URL's, and a path
that itself holds an `@` cannot be given. A scheme is recorded in lowercase.

Whatever way a list is given (a flag, `--input`, `--answers`, the REST or
GraphQL API), angee reads its entries, checks them and passes the template
one canonical value: a JSON array sorted by `name`, each entry an object
with these keys in this order.

| Key | Value |
| --- | --- |
| `name` | The last element of the repository's path, without `.git`. It must match `^[a-z0-9][a-z0-9-]*$`: the template uses it as the source's name, and so as its slot and its directories. |
| `ref` | The ref given after `@`, or `""`. |
| `repo` | The URL to clone from, as it is written to `sources.<name>.repo`. |
| `ssh` | `true` for the scp-like form and for `ssh://` URLs (`git+ssh://`, `ssh+git://`), else `false`. A template gives such a source a key. |

```json
[{"name":"angee-arp","ref":"","repo":"git@github.com:ang-ee/angee-arp.git","ssh":true}]
```

An entry of the JSON array given through `--input` or the API is a
`"<repo>[@<ref>]"` string or an object `{"repo": …, "ref": …}`. An object may
carry the `name` and the boolean `ssh` of the canonical form too, when they
are the ones its `repo` gives; any other key is refused.

A list is refused, before anything renders, when:

- an entry is none of the forms above, holds a space, a control character,
  a `?` or a `#`, or starts with `-`;
- a name does not match the pattern (uppercase letters, `.` and `_` are
  out), or is listed twice in one list, or once in each;
- a ref is empty or `@`, holds a space, a control character, `..`, `//`,
  `@{` or one of `~ ^ : ? * [ \`, starts with `-` or `/`, ends with `/` or
  `.`, or has an element that starts with `.` or ends with `.lock`;
- a URL carries credentials, which would be written to `angee.yaml` and the
  answers file: a password (`https://user:token@host/…`) under any scheme,
  any user name under a scheme other than ssh (`https://token@host/…`),
  where it is often a token, and a query string or fragment
  (`…/name.git?token=…`). No refusal quotes them: a user is shown as `***`,
  and what follows a `?` or `#` as `…`. Give the URL without them and the
  credential through the source's [`auth`](./manifest.md#a-key-of-its-own).

copier records a `type: json` answer as YAML, so the answers file holds each
list as a sequence of mappings. `angee stack update --template` reads that
back to the same canonical value, so replaying it changes nothing, and
`--answers <file>` passes it on to a new stack. A list given on an update
replaces the recorded one, even a recorded one that no longer reads as a
list; a source the template no longer renders stays in the manifest, as any
source it holds alone. An empty list is accepted by a template that declares
no such input, so an answers file recorded under another template replays.

Answers recorded by a render (`.copier-answers.stack.yml` for stacks,
`.copier-answers.yml` for workspaces and services) can be replayed with
`--answers <file>` on the create commands, and `angee stack update
--template -i` re-opens the form with the recorded values. The `--answers`
replay does not hold for the `type: path` answers of a stack whose
`ANGEE_ROOT` is not `.`: the file records them relative to the stack root,
but `--answers` passes them as new values, relative to the directory copier
renders into, so they are resolved again (`..` becomes `../..`). Pass those
with `--input` instead.

## Chained stack templates

A stack template may first render other stack templates into its target,
listed under `_angee.chain`. `stacks/dev` chains `projects/web` this way to
scaffold the project host it runs:

```yaml
# templates/stacks/dev/copier.yml
_angee:
  kind: stack
  name: dev
  chain:
    - template: ../../projects/web
      inputs:
        project_name: "${inputs.project_name}"
        repositories: "${inputs.repositories}"
        framework_workspace: true
```

- **Refs.** An entry's `template` is a [template reference](#template-references)
  or a path relative to the directory of the template that chains it. A
  template fetched from a repository (the registry, a `<repo>//<path>` ref,
  a GitHub URL) is confined to it: a relative ref that leaves its checkout,
  directly or through a symlink, is refused, and so is an absolute path or a
  `file://` repository. What it reaches on the machine is what a name
  resolves to, as for your own refs, and a name cannot climb out of the
  search paths with `..`. Whatever ref names a template in a
  repository, at the top or in a chain, its directory must lie inside that
  repository's checkout, symlinks resolved: a template path that is a
  symlink out of the repository is refused. One init or update fetches each
  repository and ref once, so a whole chain renders from that one fetch, and
  every template from a repository is checked again just before the render.
  A local template's relative refs may leave its directory.

  A template's checkout in the user cache is shared by every angee process
  of the user, so its refresh, and each render from it (a stack's, a
  workspace's or a service's), holds a lock beside it, `.repo.angee.lock`.
  Another process's refresh cannot land between the check and the render,
  nor move files a render is reading; a wait for that lock warns, and
  `ANGEE_LOCK_TIMEOUT` bounds it. Between a command's own fetch and its
  render, another process may still refresh the checkout to a newer commit
  of the same moving ref (a branch, not a tag or a commit), which the render
  then reads whole, checked. The input form reads a template's questions
  without the lock.
- **Inputs.** A chained template inherits every input of the template that
  chains it. The entry's `inputs`, substituted with `${inputs.*}` against
  the chaining template's inputs, override them, and the chained template's
  own defaults fill in what neither gives. An input two levels declare
  takes the outer level's value, default included.
- **Chains of chains.** A chained template's own `_angee.chain` expands the
  same way, its layers before it: a product template chaining `stacks/dev`
  renders `projects/web`, then `stacks/dev`, then its own files. A later
  layer overwrites an earlier one's file. A chain that reaches a template
  it is already inside is refused, and so is one deeper than 8 templates;
  the error names the chain once. A local template is the same template as
  another when their directories are, symlinks resolved; a template from a
  repository when the repository is, in any spelling or transport
  (`acme/shop`, `git@github.com:acme/shop.git`), and so are the path in it
  and the ref. The same path at another ref is another template, whose files
  and chain may differ, so `stacks/dev@v2` may chain `stacks/dev@v1`. Two
  spellings of one ref, such as `@main` and no ref on a repository whose
  default branch is `main`, are two refs: a chain through both is refused
  once one of them comes round again.
- **Where each renders.** `chain_root`, and an entry's `root`, place a
  chained template below the directory the template chaining it renders
  into, at every level.
- **Repository lists.** A `repositories` or `extra_sources` value an entry
  sets is read as `--repository` reads one ([Repositories as inputs](#repositories-as-inputs)),
  so an entry may write `'["git@github.com:acme/angee-shop.git"]'` or
  `'["acme/angee-shop@v2"]'` and the chained template loops over the
  canonical list. An entry that sets one for a template that declares no
  such input is refused.
- **One manifest per path.** When several layers render the same
  `angee.yaml`, the last to render it owns it, as it owns the file: a
  template's own manifest wins over its chain's, and a later entry's over
  an earlier one's. Its `_angee.ensure` invariants are the ones an update
  applies.

`--input`, `--answers` and the input form set the questions of the template
the command names, and only those: its answers file is the one an update
replays, so an input it does not declare would reach the chain at this
render and not at the next. Such an input is refused, at init and at
update, naming the template that would have to declare it. A product
template declares the inputs it leaves open (and marks one `immutable` to
keep a chained template's immutable input fixed), or sets them in a chain
entry. A chained template's input gets its value from the levels above it,
by inheritance or an entry, and otherwise its own default. (An empty
`repositories` or `extra_sources` list is still taken by a template that
declares none: it asks for nothing.)

### The template a stack records

`angee init` and `angee stack init` record the template they rendered in the
stack's `angee.yaml`, whatever the rendered manifest says:

```yaml
template:
  active: ang-ee/angee-django//templates/stacks/dev@v0.3.0
  answers_file: .copier-answers.stack.yml
```

`active` is a reference that resolves, from the stack's root, to the
template init rendered, as `stack update --template` resolves it:

- a repository ref or a GitHub URL, as given, pin included;
- a registry name with its kind and its pin (`dev@v1` as `stacks/dev@v1`).
  An unpinned name resolves locally first, so when a local template other
  than the registry's answers it from the stack's root, the registry
  template is recorded by its repository ref instead
  (`https://github.com/ang-ee/angee-django.git//templates/stacks/dev`);
- a local template by its name when the name resolves from the stack's root
  to the same directory (through the stack's `templates` link, say), or when
  it resolves to nothing there yet but the render itself placed a
  `templates` or `.templates` link at the stack root that points inside the
  stack: the framework's `templates -> workspaces/src/angee/templates`,
  before `angee dev` cuts that slot, so the stack follows its own slot.
  Otherwise by its absolute path: a name found only where the command ran
  would not be found again;
- an absolute path as given.

Before it is recorded, the ref is resolved again from the stack's root; one
that does not find the same template there (a `file://` repository ref its
own update would refuse, say) is replaced by the template's absolute path.
When that path is a checkout in the template cache, an update renders the
checkout as it stands and does not refresh it; just before the render, under
that checkout's lock, it still checks that the template lies inside it.

`answers_file` is the answers file that template's Copier writes
(`_answers_file`). When the template chains others, these name the
outermost one, the one the command named, and not the template whose
`angee.yaml` the stack's manifest is.

`angee stack update --template` re-renders that template at that ref, its
whole chain with it, replaying the recorded answers, which flow down the
chain as at init. To move the stack to another ref of the same template,
edit `template.active` (`…/stacks/dev@v0.4.0`) and run
`angee stack update --template`; the update records the new ref and reports
`~ template`.

### A product stack template

A product can ship its own stack template that chains a framework stack at a
tag, with the product's inputs preset, so a whole product stack is one
command with no questions:

```yaml
# templates/stacks/dev/copier.yml in github.com/acme/angee-shop
# The product's own answers file: the chained templates keep theirs.
_answers_file: .copier-answers.shop.yml

_angee:
  kind: stack
  name: shop-dev
  chain:
    - template: ang-ee/angee-django//templates/stacks/dev@v0.3.0
      inputs:
        addon_namespace: shop
        repositories: '["git@github.com:acme/angee-shop.git"]'
        roots: shop.storefront,shop.checkout
        settings_file: workspaces/src/angee-shop/deploy/dev/settings.yaml

# Asked here, so recorded here, and inherited by stacks/dev and the
# projects/web host it chains.
project_name:
  type: str
  default: shop
  help: Machine name of the stack.
```

```sh
angee init ~/stacks/shop -t git@github.com:acme/angee-shop.git//templates/stacks/dev --yes
```

The stack records `git@github.com:acme/angee-shop.git//templates/stacks/dev`
and `.copier-answers.shop.yml`, so `stack update --template` re-renders the
product template, which re-renders `stacks/dev` at `v0.3.0` and the
`projects/web` it chains at that tag. Give the product template its own
`_answers_file`: two layers that write one answers file share it, and the
last one's answers replace the other's. The product moves to a new
framework release by changing the tag in its chain entry.

## Workspace metadata

Workspace templates may declare inputs, sources to materialize, port pool
ranges to ensure, and persistent paths:

```yaml
_angee:
  kind: workspace
  name: pr
  instance_naming:
    pattern: "${inputs.branch | slug | truncate(40)}"
  inputs:
    branch:
      type: string
      required: true
  sources:
    app:
      source: app
      mode: worktree
      branch: "${inputs.branch}"
      subpath: app
  ensure:
    operator.port_pool.workspace:
      range: "8100-8199"
  persist:
    browser-data:
      subpath: .browser-data
      scope: workspace
```

When the workspace is created, each Source listed under `sources:` is
materialized (a git worktree, a local mount, etc.) on the configured
branch.

A source's `mode`, `branch`, `ref` and `subpath` accept `${...}`
substitution, so a stack can choose them through inputs without forking
the template (for example `mode: "${inputs.slot_mode}"`). The resolved
`mode` must be `worktree`, `clone` or empty; anything else fails the
create before any source is materialized. A worktree source whose
`branch` resolves to empty starts on a detached HEAD at `ref`.

### A slot per marked source

`sources:` is a fixed list. A template that should also check out whatever
repositories its stack is made of declares a prototype for them:

```yaml
_angee:
  kind: workspace
  name: src
  sources:
    angee:
      source: angee
      mode: "${inputs.slot_mode}"
      branch: "${inputs.branch_prefix}/${name | slug}"
      subpath: angee
  # One slot per stack source marked `slot: true`.
  source_slot:
    mode: "${inputs.slot_mode}"
    branch: "${inputs.branch_prefix}/${name | slug}"
```

A workspace created from it gets the slots under `sources:` and one slot for
every source the stack marks [`slot: true`](./manifest.md#a-slot-in-every-workspace).
Each such slot is named after its source and checked out at that subpath,
and is otherwise cut, recorded and rolled back as a declared slot is.

- `source_slot` takes `mode`, `branch`, `ref` and `optional`, with the same
  substitutions as a declared source. It names no `source` or `subpath`,
  which are the marked source's name, and declares no source of its own; a
  template that sets one of those is refused.
- With `optional: true`, a marked source whose slot cannot be cut is skipped
  with a warning, as an optional declared slot is.
- A marked source that a slot under `sources:` already checks out, whatever
  the slot's name, keeps that slot: it is cut once, by the declared slot's
  own rule. Otherwise a declared slot that has the source's name checks out
  another source, which is an error, and so is a declared slot at the path
  the marked source's slot would take. An optional declared slot that is
  skipped, its source not being declared, takes neither the name nor the
  path.
- The slots are cut when the workspace is created. `angee workspace update`
  and `angee workspace repair` do not add a slot for a source marked since.

Stack templates use the same Copier rendering path and must produce an
`angee.yaml` under the initialized stack root. They are typically much
simpler — just `_angee.kind: stack` plus the Jinja-templated
`angee.yaml` and any seed files (env templates, runtime overlays).

### Workspaces and stacks

A workspace and a stack are separate concerns. A workspace is files: its
rendered template and its source slots. A stack is a manifest and its
runtime, run by its own operator. A stack's services and jobs reach a
workspace through `workspace://` mounts, `workdir` and env values, so
several services and jobs can each use a different workspace:

```yaml
services:
  web:
    image: python:3.13
    workdir: workspace://pr-42/app
    mounts:
      - "workspace://pr-42/app:/app"
```

The workspace's status lists them under `mountedBy`.

A workspace template that declares `chain` or `chain_root` is refused, with
an error naming
[angee-operator#110](https://github.com/ang-ee/angee-operator/issues/110).
Workspace templates used to render a stack into the workspace tree that way,
which gave that stack's `angee.yaml` two writers and its ports two records.
To run a workspace's code in a stack of its own, create that stack as any
other (`angee stack init`) and point its services at the workspace's files.

A workspace created from a chaining template before that change keeps its
files, the stack inside included, which is now an ordinary stack at that
path. Its status reports no inner stack and `destroy` works as usual, but
`workspace update` refuses it: a render of the workspace template alone would
overwrite or delete what the chain rendered (the stack's own
`.copier-answers.yml` among them), and an update cannot switch the template a
workspace records. Destroy it and create it again from a template that
renders no stack. A stack template's own `chain:` (a stack composing
templates at its root, as `stacks/dev` chains `projects/web`) is unaffected.

### Reaching outside the template directory

copier-go confines a template's includes to its own root, the directory
holding `copier.yml`, so a template that includes a file from outside it — a
shared partial kept beside the collection, say — would not find it. Declare
how far the template reaches with `_angee.include_root`, and that ancestor
becomes the boundary instead:

```yaml
# templates/stacks/dev/copier.yml
_angee:
  kind: stack
  name: dev
  include_root: "../.."   # pins templates/, so ../_shared/ resolves
```

```jinja
{% include "../_shared/AGENTS.md.jinja" %}
```

Include names resolve against the template's root, the directory holding
`copier.yml`, as upstream Copier resolves them: from `stacks/dev`,
`../_shared/` is `stacks/_shared/`.

`include_root` is relative to the template directory and must name one of its
ancestors; an include may read the declared ancestor and nothing above it.
Angee does not infer this from directory names: how you lay out a template
collection is your business, so a collection named `hosts/` behaves exactly
like one named `stacks/`. Leave it unset for a self-contained template.

## How "self-building" works

Putting templates and Sources together, the loop is:

1. **Sources are declared** — your repos are listed under `sources:` in
   the rendered `angee.yaml`. Angee fetches and caches them.
2. **A Workspace renders a development shape** — pick a Workspace
   template, supply the inputs (branch name, base ref, port ranges).
   Angee materializes Sources on that branch and renders the template
   under the workspace tree. Workspaces are a pure file primitive — they
   never start services.
3. **Services and jobs run the workspace's code** — running services is
   always a Stack concern, not a Workspace concern. A stack's services
   and jobs reach the workspace through `workspace://` mounts, `workdir`
   and env (see [Workspaces and stacks](#workspaces-and-stacks)), and the
   usual `stack up`/`stack down`/`stack logs` commands drive them.
4. **A production Stack runs the same Sources** — point the operator at
   a different root with the same `sources:` referring to release
   branches or tags.

The templating system is therefore the only place where "what runs"
needs to change. Promoting a feature to production does not rebuild any
images or rewrite any compose files — it just updates which ref each
Source points at and re-runs `angee stack up`.

## Service templates

A Copier template with `_angee.kind: service` renders a single
`manifest.Service` entry into the outer stack. Use it when an agent
runtime or other reusable service shape needs a Dockerfile, multiple
inputs, and per-instance port allocation.

**Metadata fields** (`_angee:`):

| Field | Required | Meaning |
| --- | --- | --- |
| `kind: service` | yes | Distinguishes service templates from workspace / stack templates. |
| `name` | yes | Display name of the template. |
| `name_pattern` | no | Substitution pattern for the resolved service name. Default: `agent-${workspace.name}`. Resolved against the workspace name + template inputs. |
| `inputs` | no | Caller-supplied inputs with `required` / `default` flags. |
| `ensure` | no | Port pools the template needs in the outer stack (`operator.port_pool.<pool>`). The operator allocates one port per declared pool, scoped to `service/<name>/<pool>`. |

**Rendered output:** the template must emit a `service.yaml` containing
exactly one service entry under `services:`. Anything else (jobs,
volumes, secrets, sources) is rejected. Other files in the rendered
tree — typically `docker/Dockerfile` and friends — are reconciled into
`<stack_root>/services/<service_name>/` so the rendered
`build.context: ./services/<service_name>/docker` resolves.

**Render variables** available in Jinja:

| Variable | Source |
| --- | --- |
| `service_name` | Resolved from `name_pattern` (or `--name` override). |
| `workspace_name` | `--workspace` flag. |
| `workspace_path` | Absolute path to the workspace dir. |
| `alloc_<pool>` | Allocated port for each pool declared in `ensure`. |
| Caller inputs | Every key from `--input k=v`, over the stack's `workspace_defaults` for the template, over the template's `_angee.inputs` defaults. |

Secret markers (`${secret.foo}`) in the rendered output are resolved
at compose-render time, not at service-create time.

**Example skeleton:**

```yaml
# templates/services/my-agent/copier.yml
_subdirectory: template
_templates_suffix: .jinja
_angee:
  kind: service
  name: my-agent
  name_pattern: "agent-${workspace.name}"
  inputs:
    api_key:
      required: true
  ensure:
    operator.port_pool.acp:
      range: "3000-3999"

api_key:
  type: str
```

```yaml
# templates/services/my-agent/template/service.yaml.jinja
services:
  {{ service_name }}:
    runtime: container
    build:
      context: ./services/{{ service_name }}/docker
    ports: ["{{ alloc_acp }}:3007"]
    mounts: ["workspace://{{ workspace_name }}:/workspace"]
    env:
      API_KEY: "{{ api_key }}"
```

Run with:

```sh
angee service create \
  --template services/my-agent \
  --workspace my-pa \
  --input api_key=sk-...
```

Template-created services can be refreshed in place:

```sh
angee service update agent-my-pa --template
angee service update agent-my-pa --template --input api_key=sk-new --dry-run
angee service update agent-my-pa --template --overwrite
```

Angee tracks the last rendered assets and `service.yaml`. Updates preserve
independent local manifest edits, apply independent template edits, and report
same-field or asset conflicts before writing. Lists and scalar values are
atomic; maps such as `env`, structured `build`, and `route` merge recursively.
`--overwrite` selects the newly rendered value for conflicts. The service name,
workspace binding, and allocated ports remain authoritative from current state.
A service records the template it was made from by the directory it rendered,
so a template fetched from a repository is re-rendered from its checkout in
the template cache as it stands, not refreshed; just before the render, under
that checkout's lock, the update checks that the template still lies inside
it.

`angee service destroy agent-my-pa` removes the manifest entry,
releases the port lease, and deletes the build-context dir.

## Bundled templates

The repo ships a small set of templates under `templates/`. Today this
is just `agent-runtime`; more will follow as the host integrations
solidify.

### `agent-runtime`

Materialises a single long-running process that an external host —
today, [`angee-django`](https://github.com/ang-ee/angee-django) —
addresses over [ACP](https://github.com/anthropics/agent-client-protocol). The
template is the contract between the operator and any host that wants
to provision per-agent workspaces; the actual runtime binary is
expected to be wired in by the consuming host.

**Inputs:**

| Name | Required | Purpose |
| --- | --- | --- |
| `AGENT_ID` | yes | Identifier for this agent runtime instance. Slugged into the workspace name and passed through to the spawned process. |
| `MCP_URL` | no | URL of the MCP server the agent should connect to. Empty / unset means "no MCP". |
| `MCP_TOKEN` | no | Bearer token for `MCP_URL`. v1 stores it in the workspace env file; rotate by re-running the workspace with updated inputs. |

**Env contract.** The materialised process receives these env vars; this
shape is the load-bearing contract for host integrations:

| Env var | Source |
| --- | --- |
| `AGENT_ID` | Caller input. |
| `MCP_URL` | Caller input (may be empty). |
| `MCP_TOKEN` | Caller input (may be empty). |
| `ACP_PORT` | Allocated from the host stack's `acp` port pool — the host stack must declare one in `operator.port_pool.acp`. |
| `ACP_TOKEN` | Resolved from `${secret:acp_token}` against the operator's secret backend. The host is responsible for provisioning the secret before bringing the workspace up. |

The v1 template renders a placeholder service that prints the contract
and sleeps forever; replace the `services.agent.command` block in your
fork with the real agent runtime invocation.

**Provisioning shape (Django side):**

```graphql
mutation {
  workspaceCreate(input: {
    template: "agent-runtime"
    inputs: [
      {key: "AGENT_ID", value: "agent-claude-1"}
      {key: "MCP_URL", value: "https://mcp.internal/sse"}
      {key: "MCP_TOKEN", value: "..."}
    ]
  }) {
    name
    path
    processComposePort
  }
}
```

`workspaceCreate` only renders the workspace's files (including the inner
`angee.yaml`) and materializes its sources — it does not start the agent
process. Bring the agent up explicitly with a stack operation against the
workspace's inner root:

```sh
angee stack up --root workspaces/agent-claude-1/.angee
# or run a per-workspace operator the host can talk to over HTTP:
angee operator --root workspaces/agent-claude-1/.angee --port 9100
```

Keep this contract in lockstep with
`templates/agent-runtime/copier.yml` and the consuming host's
provisioning code. Changes to the env var names or semantics need a
coordinated bump on both sides.
