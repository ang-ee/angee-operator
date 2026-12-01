package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	gitx "github.com/ang-ee/angee-operator/internal/git"
	"github.com/ang-ee/angee-operator/internal/logctx"
	"github.com/ang-ee/angee-operator/internal/manifest"
)

// The default template registry: the repository that bare and kind-qualified
// template names (`dev`, `stacks/dev`) resolve from when no local template
// answers. Tests and enterprises override it with ANGEE_TEMPLATE_REGISTRY —
// a clone URL, an `owner/repo` GitHub shorthand, or a local repository path.
const defaultTemplateRegistry = "https://github.com/ang-ee/angee-django.git"

const templateRegistryEnv = "ANGEE_TEMPLATE_REGISTRY"

// templateRegistryRepo is the clone URL of the template registry: the
// default, an absolute local path as written (it may hold a space or an `@`,
// and carries no credential), or ANGEE_TEMPLATE_REGISTRY read as
// --repository reads a repository (parseRepositoryURL), so an `owner/name` is
// GitHub over https and `git@host:owner/name.git` is ssh. One that carries a
// credential, names a ref or takes a plaintext transport is refused
// (templateTransport).
func templateRegistryRepo() (string, error) {
	override := os.Getenv(templateRegistryEnv)
	if override == "" {
		return defaultTemplateRegistry, nil
	}
	if filepath.IsAbs(override) {
		return override, nil
	}
	entry, _, shown, err := parseRepositoryURL(override)
	if err != nil {
		return "", fmt.Errorf("%s: %w", templateRegistryEnv, err)
	}
	if entry.Ref != "" {
		return "", fmt.Errorf("%s %q names a ref: pin a template with <name>@<ref> instead", templateRegistryEnv, shown)
	}
	if _, err := templateTransport(entry.Repo, shown); err != nil {
		return "", fmt.Errorf("%s: %w", templateRegistryEnv, err)
	}
	return entry.Repo, nil
}

func isRemoteTemplateRef(ref string) bool {
	u, err := url.Parse(ref)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http")
}

// templateSource is a template ref resolved to its directory, and where that
// came from.
type templateSource struct {
	// Path is the template's directory.
	Path string
	// Ref is the ref resolveTemplate reports for it: a name kind-qualified
	// (`stacks/dev`, without its pin), every other form as given.
	Ref string
	// Checkout is the root of the repository checkout the template was
	// fetched into, for one from the registry, a `<repo>//<path>` ref or a
	// GitHub URL; "" for a local template.
	Checkout string
	// Repo is that repository's clone URL, and Pin the ref it is checked
	// out at, "" for its default branch.
	Repo, Pin string
	// Registry marks a name the template registry resolved.
	Registry bool
}

// repositoryRef is a `<repo>//<path>[@<pin>]` ref that resolves to the same
// template as source, which came from a repository checkout: a stack records
// it when a name would resolve elsewhere later (recordedStackTemplateRef).
func (source templateSource) repositoryRef() string {
	repo := source.Repo
	if repositoryFormOf(repo) == repositoryPath {
		repo = "file://" + repo
	}
	subpath, err := filepath.Rel(source.Checkout, source.Path)
	if err != nil {
		subpath = "."
	}
	ref := repo + "//" + filepath.ToSlash(subpath)
	if source.Pin != "" {
		ref += "@" + source.Pin
	}
	return ref
}

// confined refuses a template from a checkout of the template cache
// (cacheCheckout) whose directory, symlinks resolved, is not inside that
// checkout: a repository may hold a symlink to a directory elsewhere on the
// machine, which would render that directory into the stack. A local template
// is not checked.
func (source templateSource) confined() error {
	checkout := source.cacheCheckout()
	if checkout == "" || pathInside(resolvedPath(checkout), resolvedPath(source.Path)) {
		return nil
	}
	return fmt.Errorf("template %q leaves the repository it was fetched from", source.Ref)
}

// cacheCheckout is the checkout of the template cache that source's template
// is read from, which confined checks it against and a render locks
// (prepareTemplateRender): the one it was fetched into, or, for a template
// named by a path inside a checkout of the cache, that checkout. A service,
// or a stack whose ref would not resolve back, records the path it rendered
// from, which its update names. The checkout is found from the path as
// written, since a symlink in it may lead anywhere. A template outside the
// cache has none.
func (source templateSource) cacheCheckout() string {
	if source.Checkout != "" {
		return source.Checkout
	}
	base := templateCacheBase()
	rel, err := filepath.Rel(base, filepath.Clean(source.Path))
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 2 || parts[1] != "repo" {
		return ""
	}
	return filepath.Join(base, parts[0], "repo")
}

// templateIdentity tells two templates apart (templateSource.identity).
type templateIdentity struct {
	// repository is the repository's key (repositoryKey), "" for a local
	// template.
	repository string
	// path is the template's path in the repository, or a local template's
	// directory with symlinks resolved.
	path string
	// pin is the ref the repository is checked out at, "" for its default
	// branch.
	pin string
}

// identity is what tells two templates apart, when a chain is walked
// (stackChainExpansion) and when a stack's ref is resolved back to the
// template init rendered (resolvingStackTemplateRef): for a template fetched
// from a repository, that repository whatever its transport or spelling
// (repositoryKey), the template's path in it and the ref it is checked out
// at; for a local one, its directory with symlinks resolved. The same path
// at another ref is another template, whose files and chain may differ.
func (source templateSource) identity() templateIdentity {
	path := resolvedPath(source.Path)
	if source.Checkout == "" {
		return templateIdentity{path: path}
	}
	subpath, err := filepath.Rel(resolvedPath(source.Checkout), path)
	if err != nil {
		return templateIdentity{path: path}
	}
	return templateIdentity{repository: repositoryKey(source.Repo), path: filepath.ToSlash(subpath), pin: source.Pin}
}

// resolvedPath is path with its symlinks resolved, or cleaned when it cannot
// be resolved.
func resolvedPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// resolveRemoteTemplate resolves a GitHub URL template ref
// (parseGitHubTemplateRef).
func (p *Platform) resolveRemoteTemplate(ctx context.Context, ref, kind string) (templateSource, error) {
	repoURL, branch, subpath, err := parseGitHubTemplateRef(ref)
	if err != nil {
		return templateSource{}, err
	}
	repoDir, err := p.checkoutTemplateRepo(ctx, repoURL, branch)
	if err != nil {
		return templateSource{}, err
	}
	templatePath := filepath.Join(repoDir, filepath.FromSlash(subpath))
	if _, err := os.Stat(filepath.Join(templatePath, "copier.yml")); err != nil {
		if alt := alternateTemplatePath(repoDir, subpath, kind); alt != "" {
			templatePath = alt
		} else {
			return templateSource{}, fmt.Errorf("template %q was not found in cloned repository", ref)
		}
	}
	return templateSource{Path: templatePath, Ref: ref, Checkout: repoDir, Repo: repoURL, Pin: branch}, nil
}

// checkoutTemplateRepo clones or refreshes repoURL at pin, or its default
// branch, into the user cache, and returns the checkout. One checkout serves
// every template of a repository at a pin. Within an operation that carries
// a memo (withTemplateCheckouts), each repository and pin is fetched once:
// every later template of it, in a chain, its inputs and its files, reads
// that one fetch, and a server cannot answer a later fetch with other content
// after a template was checked (templateSource.confined).
func (p *Platform) checkoutTemplateRepo(ctx context.Context, repoURL, pin string) (string, error) {
	// The memo knows a repository by its canonical form (repositoryKey), so
	// two spellings of one repository are one fetch; the cache keeps one
	// checkout per spelling, since each is cloned over its own transport.
	memoKey := repositoryKey(repoURL) + "#" + pin
	memo, _ := ctx.Value(templateCheckoutsKey{}).(*templateCheckouts)
	if repoDir, ok := memo.lookup(memoKey); ok {
		return repoDir, nil
	}
	cacheRoot, err := templateCacheRoot(repoURL + "#" + pin)
	if err != nil {
		return "", err
	}
	repoDir := filepath.Join(cacheRoot, "repo")
	if err := p.refreshTemplateRepo(ctx, repoURL, repoDir, pin); err != nil {
		return "", err
	}
	memo.remember(memoKey, repoDir)
	return repoDir, nil
}

// templateCheckouts remembers, for one operation, the checkout each
// repository and pin was fetched into (checkoutTemplateRepo).
type templateCheckouts struct {
	mu   sync.Mutex
	dirs map[string]string
}

type templateCheckoutsKey struct{}

// withTemplateCheckouts returns ctx carrying a memo of template checkouts for
// the operation it starts, or ctx itself when it carries one already.
func withTemplateCheckouts(ctx context.Context) context.Context {
	if _, ok := ctx.Value(templateCheckoutsKey{}).(*templateCheckouts); ok {
		return ctx
	}
	return context.WithValue(ctx, templateCheckoutsKey{}, &templateCheckouts{dirs: map[string]string{}})
}

func (m *templateCheckouts) lookup(key string) (string, bool) {
	if m == nil {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	dir, ok := m.dirs[key]
	return dir, ok
}

func (m *templateCheckouts) remember(key, dir string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dirs[key] = dir
}

// templateCheckoutNoun names a template checkout in the messages of its
// lock (withCheckoutLock).
const templateCheckoutNoun = "template checkout"

// refreshTemplateRepo clones repoURL into repoDir, or refreshes an existing
// clone, leaving the worktree detached at ref. A branch ref tracks its remote
// (`origin/<ref>`) and the empty ref tracks the remote default branch, so a
// moving ref never serves a stale cache; a tag or SHA detaches at it verbatim.
//
// The checkout is shared by every angee process of the user, so the refresh
// holds its lock (withCheckoutLock), as a render from it does
// (prepareTemplateRender): another process's refresh never moves the files a
// render is reading, nor lands between a render's containment check and its
// read.
func (p *Platform) refreshTemplateRepo(ctx context.Context, repoURL, repoDir, ref string) (retErr error) {
	redactedURL := logctx.RedactURL(repoURL)
	finish := logctx.Step(ctx, "refreshing template registry", slog.String("url", redactedURL))
	defer func() { finish(retErr) }()
	return withCheckoutLock(ctx, repoDir, templateCheckoutNoun, func() error {
		return p.fetchTemplateRepo(ctx, repoURL, repoDir, ref)
	})
}

// fetchTemplateRepo is refreshTemplateRepo's fetch or clone, under the
// checkout's lock.
func (p *Platform) fetchTemplateRepo(ctx context.Context, repoURL, repoDir, ref string) error {
	redactedURL := logctx.RedactURL(repoURL)
	return gitx.RunNetworkOperation(ctx, "template registry refresh "+redactedURL, repoDir, func(timeoutCtx context.Context) error {
		client := p.gitClient()
		if _, err := os.Stat(filepath.Join(repoDir, ".git")); err == nil {
			if err := client.Fetch(timeoutCtx, repoDir); err != nil {
				return err
			}
			target := ref
			if target == "" {
				_, _ = client.Run(timeoutCtx, repoDir, "remote", "set-head", "origin", "--auto")
				target = "origin/HEAD"
			} else if !gitx.IsFullObjectID(ref) {
				if _, err := client.Run(timeoutCtx, repoDir, "rev-parse", "--verify", "refs/remotes/origin/"+ref); err == nil {
					target = "origin/" + ref
				}
			}
			return client.CheckoutDetached(timeoutCtx, repoDir, target)
		}
		if err := os.MkdirAll(filepath.Dir(repoDir), 0o755); err != nil {
			return err
		}
		return client.CloneRef(timeoutCtx, repoURL, repoDir, ref, "origin")
	})
}

// resolveRegistryTemplate resolves a name-shaped template ref from the
// template registry after every local candidate missed. Accepted shapes:
//
//	dev                     bare name → <kind>s/dev in the registry
//	stacks/dev              kind-qualified name in the registry
//	<any of the above>@ref  pinned to a branch, tag, or SHA
//
// The returned active ref is the kind-qualified NAME (never the repo URL), so
// a stack keeps resolving it locally first — its `templates` symlink into the
// materialized registry source — and re-reaches the registry only on a miss.
// A template in another repository (`<repo>//<path>`) is resolveRepositoryTemplate's.
func (p *Platform) resolveRegistryTemplate(ctx context.Context, ref, kind string) (templateSource, error) {
	base, pin := splitTemplateRefPin(ref)
	kindRef, err := templateKindRef(base, kind)
	if err != nil {
		return templateSource{}, templateKindError(ref, kind)
	}
	repoURL, err := templateRegistryRepo()
	if err != nil {
		return templateSource{}, err
	}
	repoDir, err := p.checkoutTemplateRepo(ctx, repoURL, pin)
	if err != nil {
		return templateSource{}, err
	}
	for _, candidate := range []string{
		filepath.Join("templates", filepath.FromSlash(kindRef)),
		filepath.Join(".templates", filepath.FromSlash(kindRef)),
		filepath.FromSlash(kindRef),
	} {
		templatePath := filepath.Join(repoDir, candidate)
		if _, err := os.Stat(filepath.Join(templatePath, "copier.yml")); err == nil {
			return templateSource{Path: templatePath, Ref: kindRef, Checkout: repoDir, Repo: repoURL, Pin: pin, Registry: true}, nil
		}
	}
	return templateSource{}, &registryTemplateMissingError{ref: ref, repoURL: repoURL}
}

// resolveRepositoryTemplate resolves a `<repo>//<path>[@<ref>]` template ref
// (splitRepositoryTemplateRef): the template at subpath in repoURL's checkout
// at pin, or its default branch. Its ref is ref as given, so a stack
// re-renders that repository at that pin.
func (p *Platform) resolveRepositoryTemplate(ctx context.Context, ref, repoURL, subpath, pin string) (templateSource, error) {
	if !filepath.IsLocal(filepath.FromSlash(subpath)) {
		return templateSource{}, fmt.Errorf("template %q: its path %q must stay inside the repository", ref, subpath)
	}
	repoDir, err := p.checkoutTemplateRepo(ctx, repoURL, pin)
	if err != nil {
		return templateSource{}, err
	}
	templatePath := filepath.Join(repoDir, filepath.FromSlash(subpath))
	if _, err := os.Stat(filepath.Join(templatePath, "copier.yml")); err != nil {
		return templateSource{}, fmt.Errorf("template %q was not found in %s", ref, logctx.RedactURL(repoURL))
	}
	return templateSource{Path: templatePath, Ref: ref, Checkout: repoDir, Repo: repoURL, Pin: pin}, nil
}

// registryTemplateMissingError reports a template registry that was fetched
// but holds no template at any candidate path.
type registryTemplateMissingError struct {
	ref     string
	repoURL string
}

func (e *registryTemplateMissingError) Error() string {
	return fmt.Sprintf("template %q was not found in the template registry %s", e.ref, logctx.RedactURL(e.repoURL))
}

// registryFallbackError explains why a template that no local candidate
// answered could not come from the template registry either. Only a fetched
// registry without the template means "not found"; a registry that could not
// be fetched (no git, no network, an unwritable cache) says so, or a clean
// machine would read a missing git as a missing template.
func registryFallbackError(ref string, err error) error {
	var missing *registryTemplateMissingError
	switch {
	case errors.As(err, &missing):
		return fmt.Errorf("template %q was not found locally or in the template registry %s", ref, logctx.RedactURL(missing.repoURL))
	case errors.Is(err, exec.ErrNotFound):
		return fmt.Errorf("template %q was not found locally, and fetching it from the template registry needs git, which is not installed or not on PATH", ref)
	default:
		// git's error carries the clone URL, to which an ANGEE_TEMPLATE_REGISTRY
		// override may add credentials.
		return fmt.Errorf("template %q was not found locally, and the template registry could not be fetched: %s", ref, strings.TrimSpace(logctx.RedactText(err.Error())))
	}
}

// splitTemplateRefPin splits a trailing `@<gitref>` pin off a name-shaped
// template ref. The pin must not contain a slash, so scoped names and paths
// pass through untouched.
func splitTemplateRefPin(ref string) (string, string) {
	at := strings.LastIndex(ref, "@")
	if at <= 0 || strings.Contains(ref[at+1:], "/") {
		return ref, ""
	}
	return ref[:at], ref[at+1:]
}

// splitRepositoryTemplateRef reads the `<repo>//<path>` form of a template
// ref, its `@<ref>` pin split off: the template at <path> in the repository
// <repo>. <repo> is read as --repository reads one (parseRepositoryURL), which
// owns the URL a repository is cloned from and so its transport: a GitHub
// `owner/name` over https, `git@host:owner/name.git` over ssh, a URL with a
// scheme as written. It returns that URL and <path>.
//
// ok is false for a ref of another form: one without a `//` after its
// repository, a repository that is an absolute path (a template directory
// path may hold `//`), or one written as none of the repository forms. An
// scp-like remote without a user is left out too, since Copier's
// `gh:owner/name` shorthand reads as one. err refuses a ref of this form
// whose repository parseRepositoryURL refuses (a URL that carries a
// credential, say), which pins the repository rather than the template, or
// which takes a plaintext transport (templateTransport).
func splitRepositoryTemplateRef(ref string) (repoURL, subpath string, ok bool, err error) {
	start := 0
	if loc := repositorySchemeRE.FindStringIndex(ref); loc != nil {
		start = loc[1]
	}
	cut := strings.Index(ref[start:], "//")
	if cut < 0 {
		return "", "", false, nil
	}
	head, tail := ref[:start+cut], strings.Trim(ref[start+cut+2:], "/")
	if head == "" || tail == "" {
		return "", "", false, nil
	}
	switch repositoryFormOf(head) {
	case repositoryPath:
		return "", "", false, nil
	case repositorySCP:
		if host, _, _ := strings.Cut(head, ":"); !strings.Contains(host, "@") {
			return "", "", false, nil
		}
	case repositoryGitHub:
		if !isGitHubRepository(head) {
			return "", "", false, nil
		}
	}
	// No refusal quotes ref: its repository may carry a credential, which
	// parseRepositoryURL masks in what it quotes.
	entry, _, shown, err := parseRepositoryURL(head)
	if err != nil {
		return "", "", true, fmt.Errorf("template %w", err)
	}
	if entry.Ref != "" {
		return "", "", true, fmt.Errorf("template repository %q is pinned: pin the template after its path, as <repo>//<path>@<ref>", shown)
	}
	if _, err := templateTransport(entry.Repo, shown); err != nil {
		return "", "", true, err
	}
	return entry.Repo, tail, true, nil
}

// Template transports. A template is what a stack runs, so it is fetched only
// over a transport that authenticates the server, or from a local repository.
const (
	templateOverHTTPS = "https"
	templateOverSSH   = "ssh"
	templateLocal     = "local"
)

// templateTransport is the transport git reaches a template repository's
// clone URL over: https, ssh (an scp-like remote or an ssh URL), or local (an
// absolute path or a file:// URL). Any other, such as plaintext http:// or
// git://, is refused, quoting the repository as shown.
func templateTransport(repoURL, shown string) (string, error) {
	switch repositoryFormOf(repoURL) {
	case repositorySCP:
		return templateOverSSH, nil
	case repositoryPath:
		return templateLocal, nil
	case repositoryURL:
		scheme, _, _ := strings.Cut(repoURL, "://")
		switch {
		case scheme == "https":
			return templateOverHTTPS, nil
		case manifest.IsSSHScheme(scheme):
			return templateOverSSH, nil
		case scheme == "file":
			return templateLocal, nil
		}
		return "", fmt.Errorf("template repository %q is reached over %s, which does not authenticate the server: give it over https or ssh", shown, scheme)
	}
	return templateOverHTTPS, nil
}

// templateKindError reports a ref that does not name a template of kind, and
// lists the forms resolveTemplate accepts. Template() passes an empty kind for
// a ref without a kind prefix and rejects absolute paths before resolving, so
// that message names the kind prefixes and leaves out paths.
func templateKindError(ref, kind string) error {
	const ownerRepo = "<owner>/<repo>//<path> (a template in a GitHub repository, over https) or <git-url>//<path> (in the repository at that URL, such as git@github.com:<owner>/<repo>.git over ssh), each optionally pinned with @<ref>"
	const gitHubURL = "a GitHub URL such as https://github.com/<owner>/<repo>/tree/<ref>/<path>"
	if kind == "" {
		return fmt.Errorf("template %q is not a template ref: expected stacks/<name>, workspaces/<name> or services/<name>, or %s; or %s", ref, ownerRepo, gitHubURL)
	}
	return fmt.Errorf("template %q is not a %s template ref: expected <name> or %ss/<name>, %s; an absolute path; or %s", ref, kind, kind, ownerRepo, gitHubURL)
}

// parseGitHubTemplateRef reads a GitHub URL template ref,
// `https://github.com/<owner>/<repo>/tree/<ref>/<path>` or
// `…/<owner>/<repo>/<path>?ref=<ref>`. Its clone URL is the repository's,
// built by parseRepositoryURL, which refuses a URL that carries a credential;
// a query other than `ref`, or a fragment, is refused too. None is quoted.
func parseGitHubTemplateRef(ref string) (repoURL string, branch string, subpath string, err error) {
	u, err := url.Parse(ref)
	if err != nil {
		// url.Parse quotes the URL, which may carry a credential.
		return "", "", "", fmt.Errorf("GitHub template URL cannot be read as a URL")
	}
	if u.Host != "github.com" {
		return "", "", "", fmt.Errorf("remote template host %q is not supported", u.Host)
	}
	query := u.Query()
	for key := range query {
		if key != "ref" {
			return "", "", "", fmt.Errorf("GitHub template URL takes no query other than ?ref=<ref>, which would be recorded in angee.yaml")
		}
	}
	if u.Fragment != "" {
		return "", "", "", fmt.Errorf("GitHub template URL takes no #fragment, which would be recorded in angee.yaml")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 3 {
		return "", "", "", fmt.Errorf("GitHub template URL must include owner, repo, and template path")
	}
	owner := parts[0]
	repo := strings.TrimSuffix(parts[1], ".git")
	rest := parts[2:]
	if len(rest) >= 3 && rest[0] == "tree" {
		branch = rest[1]
		rest = rest[2:]
	}
	if queryRef := query.Get("ref"); queryRef != "" {
		branch = queryRef
	}
	if len(rest) == 0 {
		return "", "", "", fmt.Errorf("GitHub template URL must include a template path")
	}
	if !isGitHubRepository(owner + "/" + repo) {
		return "", "", "", fmt.Errorf("GitHub template URL names no repository: %q is not <owner>/<repo>", owner+"/"+repo)
	}
	// Cloned over https whatever scheme the URL has, with its user, if any,
	// kept so parseRepositoryURL refuses it.
	spec := "https://" + u.Host + "/" + owner + "/" + repo + ".git"
	if u.User != nil {
		spec = "https://" + u.User.String() + "@" + u.Host + "/" + owner + "/" + repo + ".git"
	}
	entry, _, _, err := parseRepositoryURL(spec)
	if err != nil {
		return "", "", "", fmt.Errorf("template %w", err)
	}
	return entry.Repo, branch, strings.Join(rest, "/"), nil
}

// templateCacheRoot is the directory of the template cache that keeps the
// checkout of ref, a repository and pin: <base>/<hash>, the checkout in its
// `repo`.
func templateCacheRoot(ref string) (string, error) {
	sum := sha256.Sum256([]byte(ref))
	return filepath.Join(templateCacheBase(), hex.EncodeToString(sum[:12])), nil
}

// templateCacheBase is the directory the template cache lives in, in the
// user's cache directory.
func templateCacheBase() string {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "angee", "templates")
}

func alternateTemplatePath(repoDir string, subpath string, kind string) string {
	candidates := []string{}
	if kind != "" {
		candidates = append(candidates,
			strings.Replace(subpath, "/.templates/"+kind+"/", "/.templates/"+kind+"s/", 1),
			strings.Replace(subpath, "/templates/"+kind+"/", "/templates/"+kind+"s/", 1),
		)
	}
	for _, candidate := range candidates {
		if candidate == subpath {
			continue
		}
		path := filepath.Join(repoDir, filepath.FromSlash(candidate))
		if _, err := os.Stat(filepath.Join(path, "copier.yml")); err == nil {
			return path
		}
	}
	return ""
}
