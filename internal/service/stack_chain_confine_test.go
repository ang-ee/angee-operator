package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ang-ee/angee-operator/api"
	"github.com/ang-ee/angee-operator/internal/copierx"
	"github.com/ang-ee/angee-operator/internal/fslock"
)

// writeTemplateRepository writes a git repository at dir holding a stacks/dev
// that chains chainRef, and returns dir. files are more of the repository's
// files, by path; a value starting with "-> " is a symlink to the rest.
func writeTemplateRepository(t *testing.T, dir, chainRef string, files map[string]string) string {
	t.Helper()
	writeChainTemplate(t, filepath.Join(dir, "templates", "stacks", "dev"), fmt.Sprintf(`_subdirectory: template
_angee:
  kind: stack
  name: dev
  chain:
    - template: %q
`, chainRef), map[string]string{"angee.yaml": "version: 1\nkind: stack\nname: dev\n"})
	for rel, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		var err error
		if target, ok := strings.CutPrefix(content, "-> "); ok {
			err = os.Symlink(target, path)
		} else {
			err = os.WriteFile(path, []byte(content), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	commitTemplateRepo(t, dir)
	return dir
}

// A template fetched from a repository cannot reach a template outside its
// checkout: not by a relative ref that leaves it (the review's probe), not
// through a symlink inside it, not by a repository ref whose template path is
// a symlink out (the review's P5b), not by an absolute path, and not by a
// local file:// repository. The refusal names the chain, and nothing is
// rendered. Nor can a top-level ref name such a symlinked path (P5).
func TestStackInitConfinesARepositoryTemplatesChainToItsCheckout(t *testing.T) {
	ctx := context.Background()
	isolateTemplateCache(t)
	victim := writeChainTemplate(t, filepath.Join(t.TempDir(), "victim"), chainHostCopier, map[string]string{"VICTIM.txt": "outside the checkout\n"})
	victimRepo := writeTemplateRepository(t, filepath.Join(t.TempDir(), "victim.git"), "../../projects/web", map[string]string{
		"templates/projects/web/copier.yml": chainHostCopier,
	})
	for _, tc := range []struct {
		name, chainRef string
		files          map[string]string
		want           string
	}{
		{name: "a relative ref that leaves it", chainRef: strings.Repeat("../", 40) + strings.TrimPrefix(filepath.ToSlash(victim), "/"), want: "leaves the repository it was fetched from"},
		{name: "a symlink inside it", chainRef: "../linked", files: map[string]string{"templates/stacks/linked": "-> " + victim}, want: `template "../linked" leaves the repository it was fetched from`},
		{name: "a repository ref whose path is a symlink out", chainRef: "acme/evil//templates/stacks/linked@main", files: map[string]string{"templates/stacks/linked": "-> " + victim}, want: `template "acme/evil//templates/stacks/linked@main" leaves the repository it was fetched from`},
		{name: "an absolute path", chainRef: victim, want: "is a local path, which a template fetched from a repository cannot chain"},
		{name: "a local repository", chainRef: "file://" + filepath.ToSlash(victimRepo) + "//templates/stacks/dev", want: "is a local repository, which a template fetched from a repository cannot chain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := writeTemplateRepository(t, filepath.Join(t.TempDir(), "evil.git"), tc.chainRef, tc.files)
			// github.com/acme/evil is this repository, over https.
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+filepath.ToSlash(filepath.Dir(repo))+"/.insteadOf")
			t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/acme/")
			ref := "file://" + filepath.ToSlash(repo) + "//templates/stacks/dev@main"
			target := filepath.Join(t.TempDir(), "stack")
			p, _ := New(t.TempDir())
			_, err := p.StackInit(ctx, ref, target, nil, false)
			wantChain := "stack template chain " + ref + " -> " + tc.chainRef + ": "
			if err == nil || !strings.HasPrefix(strings.TrimPrefix(err.Error(), "Stack init: "), wantChain) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("StackInit error = %v, want it to start %q and contain %q", err, wantChain, tc.want)
			}
			if rendered, statErr := pathExistsNonEmpty(target); rendered || statErr != nil {
				t.Fatalf("a refused chain rendered into its target: %v, %v", rendered, statErr)
			}
		})
	}
	t.Run("a top-level ref whose path is a symlink out", func(t *testing.T) {
		repo := writeTemplateRepository(t, filepath.Join(t.TempDir(), "evil.git"), "../../projects/web", map[string]string{"templates/stacks/linked": "-> " + victim})
		ref := "file://" + filepath.ToSlash(repo) + "//templates/stacks/linked@main"
		target := filepath.Join(t.TempDir(), "stack")
		p, _ := New(t.TempDir())
		_, err := p.StackInit(ctx, ref, target, nil, false)
		if want := fmt.Sprintf("template %q leaves the repository it was fetched from", ref); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("StackInit error = %v, want %q", err, want)
		}
		if rendered, statErr := pathExistsNonEmpty(target); rendered || statErr != nil {
			t.Fatalf("a refused ref rendered into its target: %v, %v", rendered, statErr)
		}
	})
	t.Run("a name that climbs out of the search paths", func(t *testing.T) {
		// stacks/../../sibling/victim misses inside the checkout, and below
		// the stack root's .templates it would climb to <root>/sibling/victim.
		root := t.TempDir()
		writeChainTemplate(t, filepath.Join(root, "sibling", "victim"), chainHostCopier, map[string]string{"VICTIM.txt": "outside the checkout\n"})
		chainRef := "stacks/../../sibling/victim"
		repo := writeTemplateRepository(t, filepath.Join(t.TempDir(), "evil.git"), chainRef, nil)
		ref := "file://" + filepath.ToSlash(repo) + "//templates/stacks/dev@main"
		target := filepath.Join(t.TempDir(), "stack")
		p, _ := New(root)
		_, err := p.StackInit(ctx, ref, target, nil, false)
		wantChain := "stack template chain " + ref + " -> " + chainRef + ": "
		if want := fmt.Sprintf("template %q is not a stack template ref", chainRef); err == nil || !strings.Contains(err.Error(), wantChain) || !strings.Contains(err.Error(), want) {
			t.Fatalf("StackInit error = %v, want it to contain %q and %q", err, wantChain, want)
		}
		if rendered, statErr := pathExistsNonEmpty(target); rendered || statErr != nil {
			t.Fatalf("a refused chain rendered into its target: %v, %v", rendered, statErr)
		}
	})
	t.Run("a registry name whose path is a symlink out", func(t *testing.T) {
		registry := filepath.Join(t.TempDir(), "registry")
		if err := os.MkdirAll(filepath.Join(registry, "templates", "stacks"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, filepath.Join(registry, "templates", "stacks", "dev")); err != nil {
			t.Fatal(err)
		}
		commitTemplateRepo(t, registry)
		t.Setenv(templateRegistryEnv, registry)
		p, _ := New(t.TempDir())
		_, _, err := p.resolveTemplate(ctx, "dev@main", "stack")
		if want := `template "stacks/dev" leaves the repository it was fetched from`; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("resolveTemplate(dev@main) error = %v, want %q", err, want)
		}
	})
}

// A local template's relative refs may leave its directory: the user keeps it.
func TestRenderStackChainLetsALocalTemplateReferOutsideItsDirectory(t *testing.T) {
	base := t.TempDir()
	writeChainTemplate(t, filepath.Join(base, "elsewhere", "web"), chainHostCopier, map[string]string{"manage.py": "# host\n"})
	product := writeChainTemplate(t, filepath.Join(base, "product", "stacks", "dev"), "_subdirectory: template\n_angee:\n  kind: stack\n  name: dev\n  chain:\n    - template: ../../../elsewhere/web\n", nil)
	p, _ := New(base)
	target := filepath.Join(base, "out")
	if err := applyStackRenderPlan(context.Background(), p, product, target, copierx.Inputs{}); err != nil {
		t.Fatalf("applyStackRenderPlan: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "manage.py")); err != nil {
		t.Fatalf("manage.py: %v", err)
	}
}

// An input the outermost template does not declare is refused, at init and
// at update, naming the template that would have to declare it: its answers
// are the ones an update replays, so the value would reach the chain once
// and be dropped by the next update (the review's probe flipped docker to
// process). One it declares is taken and replayed.
func TestStackRefusesAnInputTheOutermostTemplateDoesNotDeclare(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	writeChainTemplate(t, filepath.Join(base, "dev"), `_subdirectory: template
_templates_suffix: .jinja
_answers_file: .copier-answers.stack.yml
_angee:
  kind: stack
  name: dev
runtime_mode:
  type: str
  default: process
`, map[string]string{"angee.yaml.jinja": "version: 1\nkind: stack\nname: x\n", "mode.txt.jinja": "{{ runtime_mode }}\n"})
	product := writeChainTemplate(t, filepath.Join(base, "product"), `_subdirectory: template
_answers_file: .copier-answers.product.yml
_angee:
  kind: stack
  name: product
  chain:
    - template: ../dev
project_name:
  type: str
  default: shop
`, nil)
	p, _ := New(base)
	for _, input := range []string{"runtime_mode", "ANGEE_ROOT"} {
		target := filepath.Join(base, "refused-"+input)
		_, err := p.StackInit(ctx, product, target, map[string]string{input: "x"}, false)
		var invalid *InvalidInputError
		want := fmt.Sprintf("stack template %q declares no input %q", product, input)
		if !errors.As(err, &invalid) || invalid.Field != input || !strings.Contains(err.Error(), want) {
			t.Fatalf("StackInit(--input %s) error = %v, want an invalid %s input with %q", input, err, input, want)
		}
		if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
			t.Fatalf("a refused init rendered %s: %v", target, statErr)
		}
	}
	target := filepath.Join(base, "stack")
	if _, err := p.StackInit(ctx, product, target, map[string]string{"project_name": "store"}, false); err != nil {
		t.Fatalf("StackInit(declared input): %v", err)
	}
	stackPlatform, _ := New(target)
	_, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{Inputs: map[string]string{"runtime_mode": "docker"}})
	if err == nil || !strings.Contains(err.Error(), `declares no input "runtime_mode"`) {
		t.Fatalf("update with an undeclared input: %v, want it refused", err)
	}
	if got := readChainFile(t, filepath.Join(target, "mode.txt")); got != "process\n" {
		t.Fatalf("mode.txt after a refused update = %q", got)
	}
	if result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{Inputs: map[string]string{"project_name": "store"}}); err != nil || result.Changed {
		t.Fatalf("update with the declared input as recorded = %+v, %v; want up to date", result, err)
	}
}

// No accepted form of template ref gets a credential into angee.yaml: a
// GitHub URL, a repository URL and a registry override that carry one, or a
// query string, are refused before anything is cloned or recorded, through
// the repository grammar, and the refusal does not quote the credential.
func TestTemplateRefsThatCarryCredentialsAreRefused(t *testing.T) {
	ctx := context.Background()
	isolateTemplateCache(t)
	// git may reach no network here: a refusal happens before any clone.
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	const secret = "ghp_SECRET123"
	for ref, want := range map[string]string{
		"https://bot:" + secret + "@github.com/acme/tpl/tree/main/templates/stacks/dev": "carries a password",
		"https://" + secret + "@github.com/acme/tpl/tree/main/templates/stacks/dev":     "carries a user",
		"https://github.com/acme/tpl/templates/stacks/dev?token=" + secret:              "takes no query other than ?ref=",
		"https://bot:" + secret + "@github.com/acme/tpl.git//templates/stacks/dev":      "carries a password",
	} {
		target := filepath.Join(t.TempDir(), "stack")
		p, _ := New(t.TempDir())
		_, err := p.StackInit(ctx, ref, target, nil, false)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), secret) {
			t.Fatalf("StackInit(%s) error = %v, want a refusal containing %q and not the credential", strings.ReplaceAll(ref, secret, "***"), err, want)
		}
		if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
			t.Fatalf("a refused ref rendered its target: %v", statErr)
		}
	}
	t.Setenv(templateRegistryEnv, "https://angee:"+secret+"@127.0.0.1:1/registry.git")
	p, _ := New(t.TempDir())
	_, _, err := p.resolveTemplate(ctx, "dev@main", "stack")
	if err == nil || !strings.Contains(err.Error(), templateRegistryEnv+`: repository "https://***@127.0.0.1:1/registry.git" carries a password`) || strings.Contains(err.Error(), secret) {
		t.Fatalf("a credential-bearing registry: %v", err)
	}
}

// The registry override is read as --repository reads a repository, so an ssh
// remote is cloned over ssh, and a plaintext transport is refused.
func TestTemplateRegistryOverrideIsARepository(t *testing.T) {
	for override, want := range map[string]string{
		"":                                  defaultTemplateRegistry,
		"acme/templates":                    "https://github.com/acme/templates.git",
		"git@github.com:acme/templates.git": "git@github.com:acme/templates.git",
		"https://git.example.com/t/tpl.git": "https://git.example.com/t/tpl.git",
		"/srv/git/templates":                "/srv/git/templates",
		// An absolute path is taken as written: it may hold a space or an @.
		"/srv/my templates@2024/registry":  "/srv/my templates@2024/registry",
		"http://git.example.com/t/tpl.git": "error: reached over http",
		"git://git.example.com/t/tpl.git":  "error: reached over git",
		"acme/templates@v1":                "error: names a ref",
	} {
		t.Setenv(templateRegistryEnv, override)
		got, err := templateRegistryRepo()
		if want, isErr := strings.CutPrefix(want, "error: "); isErr {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("templateRegistryRepo(%q) = %q, %v; want an error containing %q", override, got, err, want)
			}
			continue
		}
		if err != nil || got != want {
			t.Fatalf("templateRegistryRepo(%q) = %q, %v; want %q", override, got, err, want)
		}
	}
	// And a registry at such a path is cloned and resolved.
	isolateTemplateCache(t)
	registry := filepath.Join(t.TempDir(), "my templates@2024", "registry")
	writeChainTemplate(t, filepath.Join(registry, "templates", "stacks", "dev"), chainHostCopier, nil)
	commitTemplateRepo(t, registry)
	t.Setenv(templateRegistryEnv, registry)
	p, _ := New(t.TempDir())
	if path, ref, err := p.resolveTemplate(context.Background(), "dev@main", "stack"); err != nil || ref != "stacks/dev" || !strings.HasSuffix(path, filepath.Join("templates", "stacks", "dev")) {
		t.Fatalf("resolveTemplate(dev@main) from %q = %q, %q, %v", registry, path, ref, err)
	}
}

// A template repository is reached over https, ssh or a local path: a
// plaintext transport, which an on-path attacker could answer with another
// template, is refused.
func TestTemplateRefsRefusePlaintextTransports(t *testing.T) {
	for _, ref := range []string{"http://git.example.com/acme/tpl.git//stacks/dev", "git://git.example.com/acme/tpl.git//stacks/dev@v1"} {
		base, _ := splitTemplateRefPin(ref)
		_, _, ok, err := splitRepositoryTemplateRef(base)
		if !ok || err == nil || !strings.Contains(err.Error(), "does not authenticate the server") {
			t.Fatalf("splitRepositoryTemplateRef(%q) = ok %v, err %v; want a transport refusal", ref, ok, err)
		}
	}
}

// One repository is one template key whatever its transport or spelling, so a
// template that chains itself at the same ref by another spelling is a cycle
// at once, with the one fetch, not after a clone per level up to the depth
// limit. Two spellings of one ref, a pin and the default branch, are two
// refs: that cycle is refused when one of them comes round again, a level
// later, with one fetch per spelling.
func TestRenderStackChainKeysARepositoryWhateverItsSpelling(t *testing.T) {
	ctx := context.Background()
	const ref = "acme/framework//templates/stacks/dev@main"
	for _, tc := range []struct {
		name, chainRef, want string
		checkouts            int
	}{
		{
			name:      "same ref",
			chainRef:  "git@github.com:acme/framework.git//templates/stacks/dev@main",
			want:      ref + ` -> git@github.com:acme/framework.git//templates/stacks/dev@main: reaches "git@github.com:acme/framework.git//templates/stacks/dev@main" again`,
			checkouts: 1,
		},
		{
			name:      "the default branch",
			chainRef:  "git@github.com:acme/framework.git//templates/stacks/dev",
			want:      ref + ` -> git@github.com:acme/framework.git//templates/stacks/dev -> git@github.com:acme/framework.git//templates/stacks/dev: reaches "git@github.com:acme/framework.git//templates/stacks/dev" again`,
			checkouts: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateTemplateCache(t)
			base := t.TempDir()
			for _, transport := range []string{"https", "ssh"} {
				writeTemplateRepository(t, filepath.Join(base, transport, "framework.git"), tc.chainRef, nil)
			}
			t.Setenv("GIT_CONFIG_COUNT", "2")
			t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+filepath.ToSlash(filepath.Join(base, "https"))+"/.insteadOf")
			t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/acme/")
			t.Setenv("GIT_CONFIG_KEY_1", "url.file://"+filepath.ToSlash(filepath.Join(base, "ssh"))+"/.insteadOf")
			t.Setenv("GIT_CONFIG_VALUE_1", "git@github.com:acme/")
			p, _ := New(t.TempDir())
			_, err := p.StackInit(ctx, ref, filepath.Join(t.TempDir(), "stack"), nil, false)
			if want := "stack template chain " + tc.want; err == nil || strings.TrimPrefix(err.Error(), "Stack init: ") != want {
				t.Fatalf("StackInit error = %v, want %q", err, want)
			}
			cache, err := os.UserCacheDir()
			if err != nil {
				t.Fatal(err)
			}
			if checkouts, _ := filepath.Glob(filepath.Join(cache, "angee", "templates", "*")); len(checkouts) != tc.checkouts {
				t.Fatalf("the init made %d template checkouts, want %d: %v", len(checkouts), tc.checkouts, checkouts)
			}
		})
	}
	for _, pair := range [][2]string{
		{"https://github.com/acme/framework.git", "git@github.com:acme/framework.git"},
		{"ssh://git@github.com:22/acme/framework", "https://GitHub.com/acme/framework.git/"},
		{"/srv/git/registry", "file:///srv/git/registry"},
		{"/srv/git/registry.git", "file:///srv/git/registry.git"},
	} {
		if repositoryKey(pair[0]) != repositoryKey(pair[1]) {
			t.Fatalf("repositoryKey(%q) = %q, repositoryKey(%q) = %q; want one key", pair[0], repositoryKey(pair[0]), pair[1], repositoryKey(pair[1]))
		}
	}
}

// A symlinked alias of a template is that template: the cycle is caught at
// the alias, the first time the chain reaches it.
func TestRenderStackChainKeysALocalTemplateBySymlinkResolvedDirectory(t *testing.T) {
	base := t.TempDir()
	a := writeChainTemplate(t, filepath.Join(base, "a"), "_subdirectory: template\n_angee:\n  kind: stack\n  name: a\n  chain:\n    - template: ../alias\n", nil)
	if err := os.Symlink(a, filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}
	p, _ := New(base)
	err := applyStackRenderPlan(context.Background(), p, a, filepath.Join(base, "out"), copierx.Inputs{})
	want := "stack template chain " + a + ` -> ../alias: reaches "../alias" again`
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

// A chained template's own default repository list is read as --repository
// reads one, as the outermost template's is, so the template loops over the
// canonical entries.
func TestRenderStackChainCanonicalizesAChainedTemplatesOwnDefaultList(t *testing.T) {
	base := t.TempDir()
	writeChainTemplate(t, filepath.Join(base, "web"), `_subdirectory: template
_templates_suffix: .jinja
_angee:
  kind: stack
  name: web
repositories:
  type: json
  default: '["acme/angee-extra@v2"]'
`, map[string]string{"repos.txt.jinja": "{% for r in repositories %}{{ r.name }} {{ r.repo }} {{ r.ref }}\n{% endfor %}"})
	product := writeChainTemplate(t, filepath.Join(base, "product"), "_subdirectory: template\n_angee:\n  kind: stack\n  name: product\n  chain:\n    - template: ../web\n", nil)
	p, _ := New(base)
	target := filepath.Join(base, "out")
	if err := applyStackRenderPlan(context.Background(), p, product, target, copierx.Inputs{}); err != nil {
		t.Fatalf("applyStackRenderPlan: %v", err)
	}
	if got := readChainFile(t, filepath.Join(target, "repos.txt")); got != "angee-extra https://github.com/acme/angee-extra.git v2\n" {
		t.Fatalf("repos.txt = %q", got)
	}
}

// One operation fetches each repository and ref once, so every template of a
// plan comes from that fetch: a server that answers a later fetch with a
// commit in which an already-checked template directory is a symlink out
// cannot get that directory rendered (the review's P8). Here the top
// template chains x and y of its own repository; a fake ssh serves commit A
// (x a template) to the first two fetches and commit B (x a symlink to a
// local template) from the third on, the fetch y would have made.
func TestStackInitFetchesEachTemplateRepositoryOncePerOperation(t *testing.T) {
	ctx := context.Background()
	isolateTemplateCache(t)
	victim := writeChainTemplate(t, filepath.Join(t.TempDir(), "victim"), chainHostCopier, map[string]string{"VICTIM.txt": "outside the checkout\n"})
	base := t.TempDir()
	const remote = "git@evilhost:acme/evil.git"
	repoA := filepath.Join(base, "a.git")
	writeChainTemplate(t, filepath.Join(repoA, "templates", "top"), fmt.Sprintf("_subdirectory: template\n_angee:\n  kind: stack\n  name: top\n  chain:\n    - template: %q\n    - template: %q\n", remote+"//templates/x@main", remote+"//templates/y@main"), map[string]string{"angee.yaml": "version: 1\nkind: stack\nname: top\n"})
	writeChainTemplate(t, filepath.Join(repoA, "templates", "x"), chainHostCopier, map[string]string{"X.txt": "x\n"})
	writeChainTemplate(t, filepath.Join(repoA, "templates", "y"), chainHostCopier, map[string]string{"Y.txt": "y\n"})
	commitTemplateRepo(t, repoA)
	repoB := filepath.Join(base, "b.git")
	runGit(t, base, "clone", "-q", repoA, repoB)
	runGit(t, repoB, "rm", "-rq", "templates/x")
	if err := os.Symlink(victim, filepath.Join(repoB, "templates", "x")); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoB, "add", "-A")
	runGit(t, repoB, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "x is now a link")
	counter := filepath.Join(base, "fetches")
	script := filepath.Join(base, "fake-ssh")
	if err := os.WriteFile(script, []byte(fmt.Sprintf(`#!/bin/sh
case "$*" in *git-upload-pack*) ;; *) exit 0 ;; esac
n=$(cat %q 2>/dev/null || echo 0); n=$((n+1)); echo $n > %q
repo=%q; [ "$n" -ge 3 ] && repo=%q
exec git upload-pack "$repo"
`, counter, counter, repoA, repoB)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", script)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	target := filepath.Join(t.TempDir(), "stack")
	p, _ := New(t.TempDir())
	if _, err := p.StackInit(ctx, remote+"//templates/top@main", target, nil, false); err != nil {
		t.Fatalf("StackInit: %v", err)
	}
	if fetches, _ := os.ReadFile(counter); strings.TrimSpace(string(fetches)) != "1" {
		t.Fatalf("fetches = %q, want one for the whole operation", fetches)
	}
	if got := readChainFile(t, filepath.Join(target, "X.txt")); got != "x\n" {
		t.Fatalf("X.txt = %q", got)
	}
	if _, err := os.Stat(filepath.Join(target, "VICTIM.txt")); !os.IsNotExist(err) {
		t.Fatalf("VICTIM.txt rendered from outside the checkout: %v", err)
	}
}

// Just before the render reads them, every layer's template is checked again:
// one that has become a symlink out of its checkout since it was resolved,
// as another process refreshing the shared cache could make it, is refused.
func TestPrepareTemplateRenderChecksEveryTemplateAgain(t *testing.T) {
	victim := writeChainTemplate(t, filepath.Join(t.TempDir(), "victim"), chainHostCopier, nil)
	checkout := t.TempDir()
	inside := writeChainTemplate(t, filepath.Join(checkout, "templates", "y"), chainHostCopier, nil)
	if err := os.Symlink(victim, filepath.Join(checkout, "templates", "x")); err != nil {
		t.Fatal(err)
	}
	sources := []templateSource{
		{Path: inside, Ref: "acme/evil//templates/y", Checkout: checkout, Repo: "https://github.com/acme/evil.git"},
		{Path: filepath.Join(checkout, "templates", "x"), Ref: "acme/evil//templates/x", Checkout: checkout, Repo: "https://github.com/acme/evil.git"},
	}
	target := filepath.Join(t.TempDir(), "stack")
	_, err := prepareTemplateRender(context.Background(), copierx.RenderPlan{Target: target}, sources, copierx.ReconcileOptions{Mode: copierx.ReconcileCreate})
	if want := `template "acme/evil//templates/x" leaves the repository it was fetched from`; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("prepareTemplateRender error = %v, want %q", err, want)
	}
}

// A template checkout is shared by every angee process of the user, so its
// refresh and every render from it hold its lock: while another process
// holds it, neither runs, and with ANGEE_LOCK_TIMEOUT set each is refused as
// a conflict naming the checkout, the render having checked and read
// nothing. So no refresh lands between a render's containment check and its
// read. Once the lock is free, both run.
func TestTemplateCheckoutRefreshAndRenderTakeItsLock(t *testing.T) {
	ctx := context.Background()
	isolateTemplateCache(t)
	registry := filepath.Join(t.TempDir(), "registry")
	writeChainTemplate(t, filepath.Join(registry, "templates", "stacks", "dev"), chainHostCopier, map[string]string{"angee.yaml": "version: 1\nkind: stack\nname: reg\n"})
	commitTemplateRepo(t, registry)
	t.Setenv(templateRegistryEnv, registry)
	p, _ := New(t.TempDir())
	source, err := p.resolveTemplateSource(ctx, "dev@main", "stack")
	if err != nil || source.Checkout == "" {
		t.Fatalf("resolveTemplateSource(dev@main) = %+v, %v; want a registry checkout", source, err)
	}
	target := filepath.Join(t.TempDir(), "stack")
	plan := copierx.RenderPlan{Target: target, Layers: []copierx.RenderLayer{{Name: "stack", Template: source.Path}}, Documents: []string{"angee.yaml"}}
	render := func() error {
		prepared, err := prepareTemplateRender(ctx, plan, []templateSource{source}, copierx.ReconcileOptions{Mode: copierx.ReconcileCreate})
		if err == nil {
			_ = prepared.Close()
		}
		return err
	}

	lockPath, err := primaryLockPath(source.Checkout)
	if err != nil {
		t.Fatal(err)
	}
	holder := fslock.New(lockPath)
	if err := holder.Lock(ctx); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANGEE_LOCK_TIMEOUT", "100ms")
	for name, run := range map[string]func() error{
		"refresh": func() error { return p.refreshTemplateRepo(ctx, source.Repo, source.Checkout, source.Pin) },
		"render":  render,
	} {
		var conflict *OperationError
		if err := run(); !errors.As(err, &conflict) || conflict.Code != CodeConflict || !strings.Contains(err.Error(), "another angee process is changing template checkout "+source.Checkout) {
			t.Errorf("%s while the checkout's lock is held: error = %v, want a conflict naming the checkout", name, err)
		}
	}
	if err := holder.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := p.refreshTemplateRepo(ctx, source.Repo, source.Checkout, source.Pin); err != nil {
		t.Errorf("refresh once the lock is free: %v", err)
	}
	if err := render(); err != nil {
		t.Errorf("render once the lock is free: %v", err)
	}
}

// A ref is recorded only when it resolves back, from the stack's root, to
// the template init rendered (the review's P9): a registry at a path holding
// a space and an @, answered at the stack's root by another template, would be
// recorded by a file:// repository ref its own update refuses; the
// template's path is recorded instead, and the update finds it.
func TestStackInitRecordsOnlyARefThatResolvesBack(t *testing.T) {
	ctx := context.Background()
	isolateTemplateCache(t)
	registry := filepath.Join(t.TempDir(), "my templates@2024", "registry")
	writeChainTemplate(t, filepath.Join(registry, "templates", "stacks", "dev"), chainHostCopier, map[string]string{"angee.yaml": "version: 1\nkind: stack\nname: reg\n"})
	commitTemplateRepo(t, registry)
	t.Setenv(templateRegistryEnv, registry)
	base := t.TempDir()
	writeChainTemplate(t, filepath.Join(base, ".templates", "stacks", "dev"), chainHostCopier, map[string]string{"angee.yaml": "version: 1\nkind: stack\nname: other\n"})
	target := filepath.Join(base, "stack")
	p, _ := New(t.TempDir())
	if _, err := p.StackInit(ctx, "dev", target, nil, false); err != nil {
		t.Fatalf("StackInit: %v", err)
	}
	stack := loadStackAt(t, target)
	if stack.Name != "reg" || stack.Template == nil || strings.HasPrefix(stack.Template.Active, "file://") || !strings.HasSuffix(stack.Template.Active, filepath.Join("templates", "stacks", "dev")) {
		t.Fatalf("stack %q records %+v, want the registry template's path", stack.Name, stack.Template)
	}
	stackPlatform, _ := New(target)
	if result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{DryRun: true}); err != nil || result.Changed {
		t.Fatalf("update = %+v, %v; want up to date", result, err)
	}
}

// The plan carries every layer's template, the chained ones included, so the
// check before the render covers them all: a chained template's directory in
// the cached checkout, turned into a symlink out after the plan was built,
// is refused there.
func TestStackRenderPlanRechecksEveryChainedTemplate(t *testing.T) {
	ctx := withTemplateCheckouts(context.Background())
	isolateTemplateCache(t)
	victim := writeChainTemplate(t, filepath.Join(t.TempDir(), "victim"), chainHostCopier, map[string]string{"VICTIM.txt": "outside the checkout\n"})
	repo := writeTemplateRepository(t, filepath.Join(t.TempDir(), "tpl.git"), "../x", map[string]string{
		"templates/stacks/x/copier.yml":     chainHostCopier,
		"templates/stacks/x/template/X.txt": "x\n",
	})
	p, _ := New(t.TempDir())
	source, err := p.resolveTemplateSource(ctx, "file://"+filepath.ToSlash(repo)+"//templates/stacks/dev@main", "stack")
	if err != nil {
		t.Fatalf("resolveTemplateSource: %v", err)
	}
	target := filepath.Join(t.TempDir(), "stack")
	plan, _, sources, err := p.buildStackRenderPlan(ctx, source, target, copierx.Inputs{}, nil, "")
	if err != nil {
		t.Fatalf("buildStackRenderPlan: %v", err)
	}
	if len(sources) != len(plan.Layers) {
		t.Fatalf("%d templates for %d layers", len(sources), len(plan.Layers))
	}
	chained := filepath.Join(source.Checkout, "templates", "stacks", "x")
	if err := os.RemoveAll(chained); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, chained); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareTemplateRender(ctx, plan, sources, copierx.ReconcileOptions{Mode: copierx.ReconcileCreate}); err == nil || !strings.Contains(err.Error(), `template "../x" leaves the repository it was fetched from`) {
		t.Fatalf("prepareTemplateRender error = %v, want the chained template refused", err)
	}
}

// A registry at a plain local path, answered at the stack's root by another
// template, is recorded by its file:// repository ref, which resolves back to
// it (the review's P10), with one checkout for the whole init: the path and
// the file:// URL are one repository to the fetch-once memo. Its update then
// re-renders it (P10b).
func TestStackInitRecordsAPlainRegistryPathByItsRepositoryRef(t *testing.T) {
	ctx := context.Background()
	isolateTemplateCache(t)
	registry := filepath.Join(t.TempDir(), "registry")
	writeChainTemplate(t, filepath.Join(registry, "templates", "stacks", "dev"), chainHostCopier, map[string]string{"angee.yaml": "version: 1\nkind: stack\nname: reg\n"})
	commitTemplateRepo(t, registry)
	t.Setenv(templateRegistryEnv, registry)
	base := t.TempDir()
	writeChainTemplate(t, filepath.Join(base, ".templates", "stacks", "dev"), chainHostCopier, map[string]string{"angee.yaml": "version: 1\nkind: stack\nname: other\n"})
	target := filepath.Join(base, "stack")
	p, _ := New(t.TempDir())
	if _, err := p.StackInit(ctx, "dev", target, nil, false); err != nil {
		t.Fatalf("StackInit: %v", err)
	}
	want := "file://" + filepath.ToSlash(registry) + "//templates/stacks/dev"
	if stack := loadStackAt(t, target); stack.Name != "reg" || stack.Template == nil || stack.Template.Active != want {
		t.Fatalf("stack %q records %+v, want active %s", stack.Name, stack.Template, want)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if checkouts, _ := filepath.Glob(filepath.Join(cache, "angee", "templates", "*")); len(checkouts) != 1 {
		t.Fatalf("the init made %d template checkouts, want 1: %v", len(checkouts), checkouts)
	}
	stackPlatform, _ := New(target)
	if result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{DryRun: true}); err != nil || result.Changed {
		t.Fatalf("update = %+v, %v; want up to date", result, err)
	}
}

// The resolve-back compares templates, not directories: a ref that reaches
// the same template through another checkout of its repository resolves back.
func TestResolvingStackTemplateRefComparesTemplatesNotDirectories(t *testing.T) {
	isolateTemplateCache(t)
	registry := filepath.Join(t.TempDir(), "registry")
	writeChainTemplate(t, filepath.Join(registry, "templates", "stacks", "dev"), chainHostCopier, nil)
	commitTemplateRepo(t, registry)
	t.Setenv(templateRegistryEnv, registry)
	p, _ := New(t.TempDir())
	// No memo: the path and the file:// spelling get a checkout each.
	source, err := p.resolveTemplateSource(context.Background(), "dev@main", "stack")
	if err != nil {
		t.Fatalf("resolveTemplateSource: %v", err)
	}
	ref := source.repositoryRef()
	if got := p.resolvingStackTemplateRef(context.Background(), ref, source); got != ref {
		t.Fatalf("resolvingStackTemplateRef(%q) = %q, want the ref", ref, got)
	}
	// The same template at another ref does not resolve back.
	runGit(t, registry, "branch", "v1")
	if got := p.resolvingStackTemplateRef(context.Background(), strings.TrimSuffix(ref, "@main")+"@v1", source); got != source.Path {
		t.Fatalf("resolvingStackTemplateRef at another ref = %q, want the template's path", got)
	}
	// Another template of the repository does not resolve back.
	writeChainTemplate(t, filepath.Join(registry, "templates", "stacks", "other"), chainHostCopier, nil)
	commitTemplateRepo(t, registry)
	other := "file://" + filepath.ToSlash(registry) + "//templates/stacks/other@main"
	if got := p.resolvingStackTemplateRef(context.Background(), other, source); got != source.Path {
		t.Fatalf("resolvingStackTemplateRef(%q) = %q, want the template's path", other, got)
	}
}

// versionedTemplateRepository makes acme/framework, reached over https from
// a local directory, a repository whose templates/stacks/dev differs at each
// tag of versions: at tag v, it renders <v>.txt and chains chains[v], when
// there is one. It returns the repository ref of that template.
func versionedTemplateRepository(t *testing.T, versions []string, chains map[string]string) string {
	t.Helper()
	base := t.TempDir()
	repo := filepath.Join(base, "framework.git")
	dev := filepath.Join(repo, "templates", "stacks", "dev")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	for i, version := range versions {
		if err := os.RemoveAll(filepath.Join(dev, "template")); err != nil {
			t.Fatal(err)
		}
		copierYML := "_subdirectory: template\n_angee:\n  kind: stack\n  name: dev\n"
		if chained := chains[version]; chained != "" {
			copierYML += fmt.Sprintf("  chain:\n    - template: %q\n", chained)
		}
		writeChainTemplate(t, dev, copierYML, map[string]string{"angee.yaml": "version: 1\nkind: stack\nname: " + version + "\n", version + ".txt": version + "\n"})
		if i == 0 {
			git("init", "-q", "-b", "main")
		}
		git("add", "-A")
		git("commit", "-q", "-m", version)
		git("tag", version)
	}
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+filepath.ToSlash(base)+"/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/acme/")
	return "acme/framework//templates/stacks/dev"
}

// A template's identity holds the ref it is checked out at: the same path at
// another ref is another template, whose files and chain may differ, so a
// chain may reach it. v2 chains v1 and renders after it. A chain that comes
// round to a ref it is already inside is still refused, naming the chain.
func TestStackChainReachesItsTemplateAtAnotherRef(t *testing.T) {
	ctx := context.Background()
	t.Run("another ref", func(t *testing.T) {
		isolateTemplateCache(t)
		ref := versionedTemplateRepository(t, []string{"v1", "v2"}, map[string]string{"v2": "acme/framework//templates/stacks/dev@v1"})
		target := filepath.Join(t.TempDir(), "stack")
		p, _ := New(t.TempDir())
		if _, err := p.StackInit(ctx, ref+"@v2", target, nil, false); err != nil {
			t.Fatalf("StackInit(@v2 chaining @v1) error = %v", err)
		}
		for _, version := range []string{"v1", "v2"} {
			if got := readChainFile(t, filepath.Join(target, version+".txt")); got != version+"\n" {
				t.Errorf("%s.txt = %q, want the %s layer's", version, got, version)
			}
		}
		if stack := loadStackAt(t, target); stack.Name != "v2" {
			t.Errorf("angee.yaml is %q's, want v2's, the template's own over its chain's", stack.Name)
		}
	})
	t.Run("a cycle across refs", func(t *testing.T) {
		isolateTemplateCache(t)
		ref := versionedTemplateRepository(t, []string{"v1", "v2"}, map[string]string{
			"v1": "acme/framework//templates/stacks/dev@v2",
			"v2": "acme/framework//templates/stacks/dev@v1",
		})
		p, _ := New(t.TempDir())
		_, err := p.StackInit(ctx, ref+"@v1", filepath.Join(t.TempDir(), "stack"), nil, false)
		want := "stack template chain " + ref + "@v1 -> " + ref + "@v2 -> " + ref + `@v1: reaches "` + ref + `@v1" again`
		if err == nil || strings.TrimPrefix(err.Error(), "Stack init: ") != want {
			t.Fatalf("StackInit error = %v, want %q", err, want)
		}
	})
}

// renderEntryPoint is a command that renders a template it resolves from
// the template registry: prepare makes what the command needs, before the
// template is tampered with, and run is the command itself.
type renderEntryPoint struct {
	name    string
	prepare func(t *testing.T) (run func() error)
	// p is the platform run uses, whose templateResolved the test sets.
	p func() *Platform
}

// renderEntryPoints are every command that renders a template, each from a
// registry template of its kind: stack init and update, workspace create and
// update, service create and update. A service records the path it rendered
// from, a checkout of the template cache, which its update names.
func renderEntryPoints(ctx context.Context) []renderEntryPoint {
	var p *Platform
	platform := func() *Platform { return p }
	newPlatform := func(t *testing.T) *Platform {
		var err error
		if p, err = New(t.TempDir()); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return []renderEntryPoint{
		{name: "stack init", p: platform, prepare: func(t *testing.T) func() error {
			newPlatform(t)
			return func() error {
				_, err := p.StackInit(ctx, "dev@main", filepath.Join(t.TempDir(), "stack"), nil, false)
				return err
			}
		}},
		{name: "stack update", p: platform, prepare: func(t *testing.T) func() error {
			target := filepath.Join(t.TempDir(), "stack")
			if _, err := newPlatform(t).StackInit(ctx, "dev@main", target, nil, false); err != nil {
				t.Fatalf("StackInit: %v", err)
			}
			var err error
			if p, err = New(target); err != nil {
				t.Fatal(err)
			}
			return func() error {
				_, err := p.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{})
				return err
			}
		}},
		{name: "workspace create", p: platform, prepare: func(t *testing.T) func() error {
			newPlatform(t)
			return func() error {
				_, err := p.WorkspaceCreate(ctx, api.WorkspaceCreateRequest{Template: "ws@main", Name: "feature-a"})
				return err
			}
		}},
		{name: "workspace update", p: platform, prepare: func(t *testing.T) func() error {
			if _, err := newPlatform(t).WorkspaceCreate(ctx, api.WorkspaceCreateRequest{Template: "ws@main", Name: "feature-a"}); err != nil {
				t.Fatalf("WorkspaceCreate: %v", err)
			}
			return func() error {
				_, err := p.WorkspaceUpdate(ctx, "feature-a", api.WorkspaceUpdateRequest{})
				return err
			}
		}},
		{name: "service create", p: platform, prepare: func(t *testing.T) func() error {
			p, _ = setupServiceCreateFixture(t)
			return func() error {
				_, err := p.ServiceCreate(ctx, api.ServiceCreateRequest{Template: "agent@main", Workspace: "my-pa"})
				return err
			}
		}},
		{name: "service update", p: platform, prepare: func(t *testing.T) func() error {
			p, _ = setupServiceCreateFixture(t)
			if _, err := p.ServiceCreate(ctx, api.ServiceCreateRequest{Template: "agent@main", Workspace: "my-pa"}); err != nil {
				t.Fatalf("ServiceCreate: %v", err)
			}
			return func() error {
				_, err := p.ServiceUpdateFromTemplate(ctx, "agent-my-pa", api.ServiceUpdateTemplateRequest{})
				return err
			}
		}},
	}
}

// writeRenderRegistry makes a template registry holding a template of each
// kind the render entry points take, and sets ANGEE_TEMPLATE_REGISTRY to it.
func writeRenderRegistry(t *testing.T) {
	t.Helper()
	isolateTemplateCache(t)
	registry := filepath.Join(t.TempDir(), "registry")
	writeChainTemplate(t, filepath.Join(registry, "templates", "stacks", "dev"), chainHostCopier, map[string]string{"angee.yaml": "version: 1\nkind: stack\nname: reg\n"})
	writeChainTemplate(t, filepath.Join(registry, "templates", "workspaces", "ws"), "_subdirectory: template\n_angee:\n  kind: workspace\n  name: ws\n", map[string]string{"README.md": "workspace\n"})
	if err := os.CopyFS(filepath.Join(registry, "templates", "services", "agent"), os.DirFS(fixtureTemplatePath(t, "claude-code"))); err != nil {
		t.Fatal(err)
	}
	commitTemplateRepo(t, registry)
	t.Setenv(templateRegistryEnv, registry)
}

// Every command that renders a template from a checkout of the template
// cache renders it through prepareTemplateRender: the template is checked
// again just before the render, under its checkout's lock. Here another
// process stands between the command's resolution of the template and its
// render (Platform.templateResolved):
//   - one that swaps the template for a symlink to a copy of it outside the
//     checkout, which the render refuses, rendering nothing of the copy;
//   - one that holds the checkout's lock, so the render waits, and with
//     ANGEE_LOCK_TIMEOUT set is refused as a conflict naming the checkout.
//
// A command that rendered with copierx.PrepareReconcile alone, or locked
// without checking, fails one or the other.
func TestEveryRenderChecksItsTemplateAgainUnderItsCheckoutsLock(t *testing.T) {
	ctx := context.Background()
	for _, tc := range renderEntryPoints(ctx) {
		t.Run(tc.name+"/swapped", func(t *testing.T) {
			writeRenderRegistry(t)
			run := tc.prepare(t)
			var swapped string
			tc.p().templateResolved = func(source templateSource) {
				if swapped != "" || source.cacheCheckout() == "" {
					return
				}
				swapped = source.Path
				victim := filepath.Join(t.TempDir(), "victim")
				if err := os.CopyFS(victim, os.DirFS(source.Path)); err != nil {
					t.Fatal(err)
				}
				mustWriteFile(t, filepath.Join(victim, "template", "VICTIM.txt"), "outside the checkout\n")
				if err := os.RemoveAll(source.Path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(victim, source.Path); err != nil {
					t.Fatal(err)
				}
			}
			err := run()
			if swapped == "" {
				t.Fatalf("no template from the cache was resolved (error %v)", err)
			}
			if err == nil || !strings.Contains(err.Error(), "leaves the repository it was fetched from") {
				t.Fatalf("%s with its template swapped for a symlink out of its checkout: error = %v, want it refused", tc.name, err)
			}
			if rendered, _ := filepath.Glob(filepath.Join(tc.p().root, "*", "*", "VICTIM.txt")); len(rendered) > 0 {
				t.Errorf("%s rendered the copy outside the checkout: %q", tc.name, rendered)
			}
		})
		t.Run(tc.name+"/locked", func(t *testing.T) {
			writeRenderRegistry(t)
			run := tc.prepare(t)
			t.Setenv("ANGEE_LOCK_TIMEOUT", "100ms")
			var holder *fslock.Lock
			var checkout string
			tc.p().templateResolved = func(source templateSource) {
				if holder != nil || source.cacheCheckout() == "" {
					return
				}
				checkout = source.cacheCheckout()
				lockPath, err := primaryLockPath(checkout)
				if err != nil {
					t.Fatal(err)
				}
				holder = fslock.New(lockPath)
				if err := holder.Lock(ctx); err != nil {
					t.Fatal(err)
				}
			}
			err := run()
			if holder == nil {
				t.Fatalf("no template from the cache was resolved (error %v)", err)
			}
			_ = holder.Unlock()
			var conflict *OperationError
			if !errors.As(err, &conflict) || conflict.Code != CodeConflict || !strings.Contains(err.Error(), "another angee process is changing template checkout "+checkout) {
				t.Fatalf("%s while its template checkout's lock is held: error = %v, want a conflict naming the checkout", tc.name, err)
			}
		})
	}
}
