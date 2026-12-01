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
	"regexp"
	"strings"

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

func templateRegistryRepo() string {
	override := os.Getenv(templateRegistryEnv)
	if override == "" {
		return defaultTemplateRegistry
	}
	if strings.Contains(override, "://") || filepath.IsAbs(override) {
		return override
	}
	return "https://github.com/" + strings.TrimSuffix(override, ".git") + ".git"
}

func isRemoteTemplateRef(ref string) bool {
	u, err := url.Parse(ref)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http")
}

func (p *Platform) resolveRemoteTemplate(ctx context.Context, ref, kind string) (string, string, error) {
	repoURL, branch, subpath, err := parseGitHubTemplateRef(ref)
	if err != nil {
		return "", "", err
	}
	cacheRoot, err := templateCacheRoot(ref)
	if err != nil {
		return "", "", err
	}
	repoDir := filepath.Join(cacheRoot, "repo")
	if err := p.refreshTemplateRepo(ctx, repoURL, repoDir, branch); err != nil {
		return "", "", err
	}
	templatePath := filepath.Join(repoDir, filepath.FromSlash(subpath))
	if _, err := os.Stat(filepath.Join(templatePath, "copier.yml")); err != nil {
		if alt := alternateTemplatePath(repoDir, subpath, kind); alt != "" {
			templatePath = alt
		} else {
			return "", "", fmt.Errorf("template %q was not found in cloned repository", ref)
		}
	}
	return templatePath, ref, nil
}

// refreshTemplateRepo clones repoURL into repoDir, or refreshes an existing
// clone, leaving the worktree detached at ref. A branch ref tracks its remote
// (`origin/<ref>`) and the empty ref tracks the remote default branch, so a
// moving ref never serves a stale cache; a tag or SHA detaches at it verbatim.
func (p *Platform) refreshTemplateRepo(ctx context.Context, repoURL, repoDir, ref string) (retErr error) {
	redactedURL := logctx.RedactURL(repoURL)
	finish := logctx.Step(ctx, "refreshing template registry", slog.String("url", redactedURL))
	defer func() { finish(retErr) }()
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
			} else if _, err := client.Run(timeoutCtx, repoDir, "rev-parse", "--verify", "refs/remotes/origin/"+ref); err == nil {
				target = "origin/" + ref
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
func (p *Platform) resolveRegistryTemplate(ctx context.Context, ref, kind string) (string, string, error) {
	base, pin := splitTemplateRefPin(ref)
	repoURL := templateRegistryRepo()
	family := kind + "s"
	kindRef := base
	if !strings.Contains(base, "/") {
		kindRef = family + "/" + base
	}
	if !strings.HasPrefix(kindRef, family+"/") {
		return "", "", templateKindError(ref, kind)
	}
	candidates := []string{
		filepath.Join("templates", filepath.FromSlash(kindRef)),
		filepath.Join(".templates", filepath.FromSlash(kindRef)),
		filepath.FromSlash(kindRef),
	}
	cacheRoot, err := templateCacheRoot(repoURL + "#" + pin)
	if err != nil {
		return "", "", err
	}
	repoDir := filepath.Join(cacheRoot, "repo")
	if err := p.refreshTemplateRepo(ctx, repoURL, repoDir, pin); err != nil {
		return "", "", err
	}
	for _, candidate := range candidates {
		templatePath := filepath.Join(repoDir, candidate)
		if _, err := os.Stat(filepath.Join(templatePath, "copier.yml")); err == nil {
			return templatePath, kindRef, nil
		}
	}
	return "", "", &registryTemplateMissingError{ref: ref, repoURL: repoURL}
}

// resolveRepositoryTemplate resolves a `<repo>//<path>[@<ref>]` template ref
// (splitRepositoryTemplateRef): it clones or refreshes repoURL into the user
// cache, at pin or its default branch, and returns the template at subpath.
// The active ref is ref as given, so a stack re-renders that repository at
// that pin.
func (p *Platform) resolveRepositoryTemplate(ctx context.Context, ref, repoURL, subpath, pin string) (string, string, error) {
	if !filepath.IsLocal(filepath.FromSlash(subpath)) {
		return "", "", fmt.Errorf("template %q: its path %q must stay inside the repository", ref, subpath)
	}
	cacheRoot, err := templateCacheRoot(repoURL + "#" + pin)
	if err != nil {
		return "", "", err
	}
	repoDir := filepath.Join(cacheRoot, "repo")
	if err := p.refreshTemplateRepo(ctx, repoURL, repoDir, pin); err != nil {
		return "", "", err
	}
	templatePath := filepath.Join(repoDir, filepath.FromSlash(subpath))
	if _, err := os.Stat(filepath.Join(templatePath, "copier.yml")); err != nil {
		return "", "", fmt.Errorf("template %q was not found in %s", ref, logctx.RedactURL(repoURL))
	}
	return templatePath, ref, nil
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

// gitHubOwnerRE and gitHubRepoRE match GitHub owner and repository names (a
// repository may start with a dot, as `.github` does). They keep refs such as
// `gh:owner/repo//path` out of the owner/repo form, so those get the
// template-kind error listing the accepted forms instead of a failed clone.
var (
	gitHubOwnerRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)
	gitHubRepoRE  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// splitRepositoryTemplateRef reads the `<repo>//<path>` form of a template
// ref, its `@<ref>` pin split off: the template at <path> in the repository
// <repo>. <repo> is read as --repository reads one (parseRepositoryURL), which
// owns the URL a repository is cloned from and so its transport: a GitHub
// `owner/name` over https, `git@host:owner/name.git` over ssh, a URL with a
// scheme as written. It returns that URL and <path>.
//
// ok is false for a ref of another form: one without a `//` after its
// repository, or whose repository is none of a URL with a scheme, an
// scp-like remote that names its user, or a GitHub `owner/name`. An scp-like
// remote without a user is left out, since Copier's `gh:owner/name` shorthand
// reads as one. err refuses a ref of this form whose repository
// parseRepositoryURL refuses (a URL that carries a password, say), or which
// pins the repository rather than the template.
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
	colon := strings.Index(head, ":")
	switch {
	case start > 0:
	case colon > 0 && !manifest.IsRelativeURL(head) && strings.Contains(head[:colon], "@"):
	default:
		parts := strings.Split(head, "/")
		if len(parts) != 2 || !gitHubOwnerRE.MatchString(parts[0]) ||
			!gitHubRepoRE.MatchString(parts[1]) || parts[1] == "." || parts[1] == ".." {
			return "", "", false, nil
		}
	}
	// Neither refusal quotes ref: its repository may carry a credential,
	// which parseRepositoryURL masks in what it quotes.
	entry, _, shown, err := parseRepositoryURL(head)
	if err != nil {
		return "", "", true, fmt.Errorf("template %w", err)
	}
	if entry.Ref != "" {
		return "", "", true, fmt.Errorf("template repository %q is pinned: pin the template after its path, as <repo>//<path>@<ref>", shown)
	}
	return entry.Repo, tail, true, nil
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

func parseGitHubTemplateRef(ref string) (repoURL string, branch string, subpath string, err error) {
	u, err := url.Parse(ref)
	if err != nil {
		return "", "", "", err
	}
	if u.Host != "github.com" {
		return "", "", "", fmt.Errorf("remote template host %q is not supported", u.Host)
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
	if queryRef := u.Query().Get("ref"); queryRef != "" {
		branch = queryRef
	}
	if len(rest) == 0 {
		return "", "", "", fmt.Errorf("GitHub template URL must include a template path")
	}
	return fmt.Sprintf("https://github.com/%s/%s.git", owner, repo), branch, strings.Join(rest, "/"), nil
}

func templateCacheRoot(ref string) (string, error) {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	sum := sha256.Sum256([]byte(ref))
	return filepath.Join(base, "angee", "templates", hex.EncodeToString(sum[:12])), nil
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
