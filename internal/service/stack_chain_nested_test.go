package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ang-ee/angee-operator/internal/copierx"
	"github.com/ang-ee/angee-operator/internal/manifest"
)

// The framework side of a three-level chain: stacks/dev chains projects/web by
// a ref relative to its own directory, as the framework's stacks/dev does.
// Each level declares project_name, addon_namespace and runtime_mode with its
// own default, so a rendered value tells which level it came from.
const (
	nestedStackCopier = `_subdirectory: template
_templates_suffix: .jinja
_answers_file: .copier-answers.stack.yml
_angee:
  kind: stack
  name: dev
  chain:
    - template: ../../projects/web
      inputs:
        project_name: "${inputs.project_name}"
        repositories: "${inputs.repositories}"
        host_flag: "set by dev"
project_name:
  type: str
  default: app
addon_namespace:
  type: str
  default: app
runtime_mode:
  type: str
  default: process
repositories:
  type: json
  default: "[]"
`
	nestedStackManifest = `version: 1
kind: stack
name: {{ project_name }}
template:
  active: stacks/dev
  answers_file: .copier-answers.stack.yml
sources:
{% for repository in repositories %}  {{ repository.name }}:
    kind: git
    repo: {{ repository.repo|to_json }}
    default_ref: {{ repository.ref|default:"main"|to_json }}
{% endfor %}services:
  web:
    runtime: container
    image: nginx:latest
`
	nestedHostCopier = `_subdirectory: template
_templates_suffix: .jinja
_angee:
  kind: stack
  name: web
project_name:
  type: str
  default: web
addon_namespace:
  type: str
  default: web
runtime_mode:
  type: str
  default: web
host_flag:
  type: str
  default: unset
repositories:
  type: json
  default: "[]"
`
	nestedHostManage = `# {{ project_name }} {{ addon_namespace }} {{ runtime_mode }} {{ host_flag }}
{% for repository in repositories %}{{ repository.name }} {{ repository.repo }} {{ repository.ref }} {{ repository.ssh }}
{% endfor %}`
)

// writeNestedFramework writes the framework's stacks/dev and projects/web under
// root/templates and returns stacks/dev's directory. transport is written to
// the host's transport.txt, to tell one checkout of the framework from another.
func writeNestedFramework(t *testing.T, root, transport string) string {
	t.Helper()
	writeChainTemplate(t, filepath.Join(root, "templates", "projects", "web"), nestedHostCopier, map[string]string{
		"manage.py.jinja":     nestedHostManage,
		"shared.txt.jinja":    "web\n",
		"transport.txt.jinja": transport + "\n",
	})
	return writeChainTemplate(t, filepath.Join(root, "templates", "stacks", "dev"), nestedStackCopier, map[string]string{
		"angee.yaml.jinja": nestedStackManifest,
		"shared.txt.jinja": "dev\n",
	})
}

// writeProductTemplate writes a product's thin stack template at dir: it
// renders only PRODUCT.md and shared.txt, asks project_name, and chains
// frameworkRef with its addon_namespace and its repositories preset.
func writeProductTemplate(t *testing.T, dir, frameworkRef, namespace string) string {
	t.Helper()
	return writeChainTemplate(t, dir, fmt.Sprintf(`_subdirectory: template
_templates_suffix: .jinja
_answers_file: .copier-answers.shop.yml
_angee:
  kind: stack
  name: shop
  chain:
    - template: %q
      inputs:
        addon_namespace: %s
        repositories: '["git@github.com:acme/angee-shop.git", "acme/angee-extra@v2"]'
project_name:
  type: str
  default: shop
`, frameworkRef, namespace), map[string]string{
		"PRODUCT.md.jinja": "{{ project_name }}'s stack\n",
		"shared.txt.jinja": "product\n",
	})
}

func loadStackAt(t *testing.T, root string) *manifest.Stack {
	t.Helper()
	stack, err := manifest.LoadFile(manifest.Path(root))
	if err != nil {
		t.Fatalf("load %s: %v", root, err)
	}
	return stack
}

// A product template chains the framework's stacks/dev, which chains its
// projects/web host: every level renders, each from refs relative to its own
// directory, inputs flow down by name with each entry's presets over them and
// each template's defaults under them, a preset repository list is read as
// --repository reads one, and the outermost layer's file wins. The stack
// records the product template, not stacks/dev whose manifest it is, and an
// update re-renders the whole chain from the product template.
func TestStackInitExpandsNestedChainsAndRecordsTheOutermostTemplate(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	writeNestedFramework(t, filepath.Join(base, "framework"), "local")
	product := writeProductTemplate(t, filepath.Join(base, "product", "templates", "stacks", "dev"),
		"../../../../framework/templates/stacks/dev", "shop")
	target := filepath.Join(base, "stack")

	p, err := New(base)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.StackInit(ctx, product, target, nil, false); err != nil {
		t.Fatalf("StackInit: %v", err)
	}

	// project_name: the product's default, passed on by dev's entry.
	// addon_namespace: the product's preset, inherited by the host by name.
	// runtime_mode: dev's default, which the host inherits over its own.
	// host_flag: dev's preset. The repositories are canonical at every level.
	wantManage := "# shop shop process set by dev\n" +
		"angee-extra https://github.com/acme/angee-extra.git v2 False\n" +
		"angee-shop git@github.com:acme/angee-shop.git  True\n"
	if got := readChainFile(t, filepath.Join(target, "manage.py")); got != wantManage {
		t.Fatalf("manage.py = %q, want %q", got, wantManage)
	}
	if got := readChainFile(t, filepath.Join(target, "PRODUCT.md")); got != "shop's stack\n" {
		t.Fatalf("PRODUCT.md = %q", got)
	}
	if got := readChainFile(t, filepath.Join(target, "shared.txt")); got != "product\n" {
		t.Fatalf("shared.txt = %q, want the outermost layer's", got)
	}
	stack := loadStackAt(t, target)
	if stack.Name != "shop" {
		t.Fatalf("stack name = %q, want shop", stack.Name)
	}
	if got := stack.Sources["angee-shop"]; got.Repo != "git@github.com:acme/angee-shop.git" || got.DefaultRef != "main" {
		t.Fatalf("source angee-shop = %+v", got)
	}
	if got := stack.Sources["angee-extra"]; got.Repo != "https://github.com/acme/angee-extra.git" || got.DefaultRef != "v2" {
		t.Fatalf("source angee-extra = %+v", got)
	}
	want := manifest.Template{Active: product, AnswersFile: ".copier-answers.shop.yml"}
	if stack.Template == nil || *stack.Template != want {
		t.Fatalf("template = %+v, want %+v", stack.Template, want)
	}
	if _, answers, err := readTemplateAnswers(filepath.Join(target, ".copier-answers.shop.yml")); err != nil || answers["project_name"] != "shop" {
		t.Fatalf("product answers = %v, %v", answers, err)
	}

	stackPlatform, err := New(target)
	if err != nil {
		t.Fatalf("New(stack): %v", err)
	}
	if result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{}); err != nil || result.Changed {
		t.Fatalf("unchanged update = %+v, %v; want up to date", result, err)
	}

	// The update re-renders from the product: its new preset reaches the host,
	// and an input given now flows down the chain and is recorded.
	writeProductTemplate(t, product, "../../../../framework/templates/stacks/dev", "shop2")
	result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{Inputs: map[string]string{"project_name": "store"}})
	if err != nil || !result.Changed {
		t.Fatalf("update = %+v, %v; want changed", result, err)
	}
	if got := readChainFile(t, filepath.Join(target, "manage.py")); !strings.HasPrefix(got, "# store shop2 process set by dev\n") {
		t.Fatalf("manage.py after update = %q", got)
	}
	stack = loadStackAt(t, target)
	if stack.Name != "store" || stack.Template == nil || *stack.Template != want {
		t.Fatalf("stack after update: name %q, template %+v; want store, %+v", stack.Name, stack.Template, want)
	}
	if result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{}); err != nil || result.Changed {
		t.Fatalf("replayed update = %+v, %v; want up to date", result, err)
	}
}

// chain_root and an entry's root place each chained template below the
// directory the template chaining it renders into, at every level.
func TestRenderStackChainPlacesNestedLayersBelowTheirParent(t *testing.T) {
	base := t.TempDir()
	writeChainTemplate(t, filepath.Join(base, "web"), chainHostCopier, map[string]string{"manage.py.jinja": "# host\n"})
	writeChainTemplate(t, filepath.Join(base, "dev"), `_subdirectory: template
_angee:
  kind: stack
  name: dev
  chain:
    - template: ../web
      root: inner
`, map[string]string{"dev.txt": "dev\n"})
	product := writeChainTemplate(t, filepath.Join(base, "product"), `_subdirectory: template
_angee:
  kind: stack
  name: product
  chain_root: outer
  chain:
    - template: ../dev
`, nil)
	p, _ := New(base)
	target := filepath.Join(base, "out")
	if err := applyStackRenderPlan(context.Background(), p, product, target, copierx.Inputs{}); err != nil {
		t.Fatalf("applyStackRenderPlan: %v", err)
	}
	for _, rel := range []string{"outer/dev.txt", "outer/inner/manage.py"} {
		if _, err := os.Stat(filepath.Join(target, rel)); err != nil {
			t.Fatalf("expected %s: %v", rel, err)
		}
	}
}

// A chain that reaches a template it is already inside is refused, and so is
// one deeper than maxStackChainDepth; each error names the chain.
func TestRenderStackChainRefusesCyclesAndDeepChains(t *testing.T) {
	t.Run("cycle", func(t *testing.T) {
		base := t.TempDir()
		chainTo := func(ref string) string {
			return fmt.Sprintf("_subdirectory: template\n_angee:\n  kind: stack\n  name: x\n  chain:\n    - template: %q\n", ref)
		}
		writeChainTemplate(t, filepath.Join(base, "a"), chainTo("../b"), nil)
		writeChainTemplate(t, filepath.Join(base, "b"), chainTo("../a"), nil)
		product := writeChainTemplate(t, filepath.Join(base, "product"), chainTo("../a"), nil)
		p, _ := New(base)
		err := applyStackRenderPlan(context.Background(), p, product, filepath.Join(base, "out"), copierx.Inputs{})
		// The chain is named once, however deep the refusal is.
		want := "stack template chain " + product + ` -> ../a -> ../b -> ../a: reaches "../a" again`
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v, want %q", err, want)
		}
		if _, statErr := os.Stat(filepath.Join(base, "out")); !os.IsNotExist(statErr) {
			t.Fatalf("a refused chain rendered into its target: %v", statErr)
		}
	})
	t.Run("depth", func(t *testing.T) {
		base := t.TempDir()
		for level := 0; level <= maxStackChainDepth+1; level++ {
			copierYML := "_subdirectory: template\n_angee:\n  kind: stack\n  name: x\n"
			if level <= maxStackChainDepth {
				copierYML += fmt.Sprintf("  chain:\n    - template: ../t%d\n", level+1)
			}
			writeChainTemplate(t, filepath.Join(base, fmt.Sprintf("t%d", level)), copierYML, nil)
		}
		p, _ := New(base)
		err := applyStackRenderPlan(context.Background(), p, filepath.Join(base, "t0"), filepath.Join(base, "out"), copierx.Inputs{})
		trail := []string{filepath.Join(base, "t0")}
		for level := 1; level <= maxStackChainDepth+1; level++ {
			trail = append(trail, fmt.Sprintf("../t%d", level))
		}
		want := fmt.Sprintf("stack template chain %s: is deeper than %d templates", strings.Join(trail, " -> "), maxStackChainDepth)
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v, want %q", err, want)
		}
		// One level less is the deepest chain taken.
		if err := applyStackRenderPlan(context.Background(), p, filepath.Join(base, "t1"), filepath.Join(base, "ok"), copierx.Inputs{}); err != nil {
			t.Fatalf("a chain %d deep: %v", maxStackChainDepth, err)
		}
	})
}

// A repository list a chain entry sets for a template that takes none is
// refused, as --repository is, rather than rendered into nothing.
func TestRenderStackChainRefusesARepositoryListTheChainedTemplateDoesNotTake(t *testing.T) {
	base := t.TempDir()
	writeChainTemplate(t, filepath.Join(base, "web"), chainHostCopier, nil)
	product := writeChainTemplate(t, filepath.Join(base, "product"), `_subdirectory: template
_angee:
  kind: stack
  name: product
  chain:
    - template: ../web
      inputs:
        repositories: '["acme/angee-shop"]'
`, nil)
	p, _ := New(base)
	err := applyStackRenderPlan(context.Background(), p, product, filepath.Join(base, "out"), copierx.Inputs{})
	var invalid *InvalidInputError
	if !errors.As(err, &invalid) || !strings.Contains(err.Error(), `declares no input "repositories"`) {
		t.Fatalf("err = %v, want an InvalidInputError naming the undeclared input", err)
	}
}

// A recorded answer to the outermost template's path input is already
// resolved, so every level below that inherits it unchanged takes it as it
// is: the host renders the same path at init and after each update (#121).
func TestStackUpdateFromTemplateKeepsNestedChainPathInputs(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	writeChainTemplate(t, filepath.Join(base, ".templates", "projects", "web"), `_subdirectory: template
_templates_suffix: .jinja
_answers_file: .copier-answers.host.yml
_angee:
  kind: stack
  name: web
PROJECT_PATH:
  type: path
  default: "."
`, map[string]string{"host-path.txt.jinja": "{{ PROJECT_PATH }}\n"})
	writeChainTemplate(t, filepath.Join(base, ".templates", "stacks", "middle"), `_subdirectory: template
_templates_suffix: .jinja
_answers_file: .copier-answers.middle.yml
_angee:
  kind: stack
  name: middle
  chain:
    - template: ../../projects/web
`, nil)
	stackDir := writeChainTemplate(t, filepath.Join(base, ".templates", "stacks", "local"), `_subdirectory: template
_templates_suffix: .jinja
_answers_file: .copier-answers.yml
_angee:
  kind: stack
  name: local
  chain:
    - template: ../middle
ANGEE_ROOT:
  type: str
  default: .angee
PROJECT_PATH:
  type: path
  default: "."
`, map[string]string{"{{ ANGEE_ROOT }}/angee.yaml.jinja": "version: 1\nkind: stack\nname: demo\n"})
	p, _ := New(base)
	initialized, err := p.StackInit(ctx, stackDir, base, map[string]string{"ANGEE_ROOT": ".angee"}, false)
	if err != nil {
		t.Fatalf("StackInit: %v", err)
	}
	if got := readChainFile(t, filepath.Join(base, "host-path.txt")); got != "..\n" {
		t.Fatalf("initial host-path.txt = %q", got)
	}
	stackPlatform, _ := New(initialized.Root)
	for run := 1; run <= 2; run++ {
		if _, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{}); err != nil {
			t.Fatalf("StackUpdateFromTemplate run %d: %v", run, err)
		}
		if got := readChainFile(t, filepath.Join(base, "host-path.txt")); got != "..\n" {
			t.Fatalf("host-path.txt after update %d = %q", run, got)
		}
	}
}

// The stack records a ref that resolves again, from the stack's root, to
// the template its init resolved: a registry name with its kind and pin
// unless a local template would answer it there, a repository ref as given,
// and a local name only when it resolves to the same directory from the
// stack's root, else the template's absolute path.
func TestRecordedStackTemplateRefResolvesToTheSameTemplate(t *testing.T) {
	base := t.TempDir()
	stackRoot := filepath.Join(base, "stack")
	checkout := filepath.Join(base, "cache", "repo")
	registry := templateSource{Path: filepath.Join(checkout, "templates", "stacks", "dev"), Ref: "stacks/dev", Checkout: checkout, Repo: "https://github.com/ang-ee/angee-django.git", Registry: true}
	elsewhere := writeChainTemplate(t, filepath.Join(base, "elsewhere", "stacks", "dev"), chainHostCopier, nil)
	for _, tc := range []struct {
		name, given string
		source      templateSource
		local       string // a template written at stackRoot/.templates/stacks/dev, or none
		want        string
	}{
		{name: "a pinned registry name", given: "dev@v0.3.0", source: registry, want: "stacks/dev@v0.3.0"},
		{name: "a registry name no local template answers", given: "dev", source: registry, want: "stacks/dev"},
		{name: "a registry name another local template answers", given: "dev", source: registry, local: "other", want: "https://github.com/ang-ee/angee-django.git//templates/stacks/dev"},
		{name: "a repository ref", given: "acme/tpl//templates/stacks/dev@v1", source: templateSource{Path: filepath.Join(checkout, "templates", "stacks", "dev"), Ref: "acme/tpl//templates/stacks/dev@v1", Checkout: checkout, Repo: "https://github.com/acme/tpl.git", Pin: "v1"}, want: "acme/tpl//templates/stacks/dev@v1"},
		{name: "an absolute path", given: elsewhere, source: templateSource{Path: elsewhere, Ref: elsewhere}, want: elsewhere},
		{name: "a local name the stack's root resolves elsewhere", given: "dev", source: templateSource{Path: elsewhere, Ref: "stacks/dev"}, local: "other", want: elsewhere},
		{name: "a local name the stack's root does not resolve", given: "dev", source: templateSource{Path: elsewhere, Ref: "stacks/dev"}, want: elsewhere},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := filepath.Join(stackRoot, ".templates", "stacks", "dev")
			if err := os.RemoveAll(filepath.Join(stackRoot, ".templates")); err != nil {
				t.Fatal(err)
			}
			if tc.local != "" {
				writeChainTemplate(t, local, chainHostCopier, nil)
			}
			if got, _ := recordedStackTemplateRef(tc.source, tc.given, stackRoot, false); got != tc.want {
				t.Fatalf("recordedStackTemplateRef(%q) = %q, want %q", tc.given, got, tc.want)
			}
		})
	}
}

// A local stack template that renders `active: {{ _src_path }}` and is found
// by name under the root a command ran from, not the stack's, is recorded by
// its absolute path, so the stack's update finds it again (it found nothing
// when the name was recorded). A name the stack's own `templates` link
// resolves to the same template is recorded as the name.
func TestStackInitRecordsANameOnlyWhenTheStackResolvesItToTheSameTemplate(t *testing.T) {
	ctx := context.Background()
	isolateTemplateCache(t)
	// An empty registry: a name the stack cannot resolve locally is missing.
	registry := filepath.Join(t.TempDir(), "registry")
	writeChainTemplate(t, filepath.Join(registry, "templates", "stacks", "other"), chainHostCopier, nil)
	commitTemplateRepo(t, registry)
	t.Setenv(templateRegistryEnv, registry)

	t.Run("instance flavour", func(t *testing.T) {
		base := t.TempDir()
		local := writeChainTemplate(t, filepath.Join(base, ".templates", "stacks", "local"), `_subdirectory: template
_templates_suffix: .jinja
_answers_file: .copier-answers.stack.yml
_angee:
  kind: stack
  name: local
`, map[string]string{"angee.yaml.jinja": "version: 1\nkind: stack\nname: inst\n"})
		target := filepath.Join(t.TempDir(), "stack")
		p, _ := New(base)
		if _, err := p.StackInit(ctx, "local", target, nil, false); err != nil {
			t.Fatalf("StackInit: %v", err)
		}
		if stack := loadStackAt(t, target); stack.Template == nil || stack.Template.Active != local {
			t.Fatalf("template = %+v, want active %s", stack.Template, local)
		}
		stackPlatform, _ := New(target)
		if result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{}); err != nil || result.Changed {
			t.Fatalf("update = %+v, %v; want up to date", result, err)
		}
	})
	t.Run("through the stack's templates link", func(t *testing.T) {
		base := t.TempDir()
		templates := filepath.Join(base, "framework", "templates")
		dev := writeChainTemplate(t, filepath.Join(templates, "stacks", "dev"), `_subdirectory: template
_templates_suffix: .jinja
_preserve_symlinks: true
_angee:
  kind: stack
  name: dev
`, map[string]string{"angee.yaml.jinja": "version: 1\nkind: stack\nname: dev\n"})
		if err := os.Symlink(templates, filepath.Join(dev, "template", "templates")); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "stack")
		p, _ := New(filepath.Join(base, "framework"))
		if _, err := p.StackInit(ctx, "dev", target, nil, false); err != nil {
			t.Fatalf("StackInit: %v", err)
		}
		if stack := loadStackAt(t, target); stack.Template == nil || stack.Template.Active != "stacks/dev" {
			t.Fatalf("template = %+v, want active stacks/dev", stack.Template)
		}
		stackPlatform, _ := New(target)
		if result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{}); err != nil || result.Changed {
			t.Fatalf("update = %+v, %v; want up to date", result, err)
		}
		// Without the link, the stack's root would not find the name: its path is recorded.
		if err := os.Remove(filepath.Join(dev, "template", "templates")); err != nil {
			t.Fatal(err)
		}
		bare := filepath.Join(t.TempDir(), "bare")
		if _, err := p.StackInit(ctx, "dev", bare, nil, false); err != nil {
			t.Fatalf("StackInit without the link: %v", err)
		}
		if stack := loadStackAt(t, bare); stack.Template == nil || stack.Template.Active != dev {
			t.Fatalf("template without the link = %+v, want active %s", stack.Template, dev)
		}
	})
}

// A stack made from a pinned registry name records the pin, so its update
// re-renders that ref of the registry and not the registry's current one.
func TestStackInitRecordsAPinnedRegistryName(t *testing.T) {
	ctx := context.Background()
	t.Setenv(templateRegistryEnv, writeRegistryRepo(t))
	isolateTemplateCache(t)
	target := filepath.Join(t.TempDir(), "stack")
	p, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.StackInit(ctx, "dev@main", target, nil, false); err != nil {
		t.Fatalf("StackInit: %v", err)
	}
	want := manifest.Template{Active: "stacks/dev@main", AnswersFile: ".copier-answers.yml"}
	if stack := loadStackAt(t, target); stack.Template == nil || *stack.Template != want {
		t.Fatalf("template = %+v, want %+v", stack.Template, want)
	}
	stackPlatform, _ := New(target)
	if result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{}); err != nil || result.Changed {
		t.Fatalf("update = %+v, %v; want up to date", result, err)
	}
}

// isolateTemplateCache points the user cache, where remote templates are
// cloned, at a directory of the test's own (HOME for macOS, XDG for Linux).
func isolateTemplateCache(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
}

// commitTemplateRepo makes dir a git repository on main holding what it has.
func commitTemplateRepo(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "-A"},
		{"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "templates"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// githubRemotes makes git reach github.com's acme repositories in local
// directories, one for https and one for ssh, and returns them. Each holds
// the framework templates as acme/framework, its transport in transport.txt,
// so a render tells which URL the operator cloned.
func githubRemotes(t *testing.T) (httpsDir, sshDir string) {
	t.Helper()
	base := t.TempDir()
	httpsDir, sshDir = filepath.Join(base, "https"), filepath.Join(base, "ssh")
	for dir, transport := range map[string]string{httpsDir: "https", sshDir: "ssh"} {
		repo := filepath.Join(dir, "framework.git")
		writeNestedFramework(t, repo, transport)
		commitTemplateRepo(t, repo)
	}
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+filepath.ToSlash(httpsDir)+"/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/acme/")
	t.Setenv("GIT_CONFIG_KEY_1", "url.file://"+filepath.ToSlash(sshDir)+"/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_1", "git@github.com:acme/")
	return httpsDir, sshDir
}

// A product template chains the framework's stacks/dev from its repository at
// a tag: the chained template resolves as a remote template, and its own
// relative ref (../../projects/web) resolves inside that checkout. A GitHub
// owner/name is cloned over https and an scp-like remote over ssh, as
// --repository clones them.
func TestStackInitExpandsARemoteChainOverTheRepositorysTransport(t *testing.T) {
	ctx := context.Background()
	isolateTemplateCache(t)
	githubRemotes(t)
	for _, tc := range []struct{ ref, transport string }{
		{"acme/framework//templates/stacks/dev@main", "https"},
		{"git@github.com:acme/framework.git//templates/stacks/dev@main", "ssh"},
	} {
		t.Run(tc.transport, func(t *testing.T) {
			base := t.TempDir()
			product := writeProductTemplate(t, filepath.Join(base, "product"), tc.ref, "shop")
			target := filepath.Join(base, "stack")
			p, _ := New(base)
			if _, err := p.StackInit(ctx, product, target, nil, false); err != nil {
				t.Fatalf("StackInit: %v", err)
			}
			if got := readChainFile(t, filepath.Join(target, "transport.txt")); got != tc.transport+"\n" {
				t.Fatalf("transport.txt = %q, want %s", got, tc.transport)
			}
			if got := readChainFile(t, filepath.Join(target, "manage.py")); !strings.HasPrefix(got, "# shop shop process set by dev\n") {
				t.Fatalf("manage.py = %q", got)
			}
			stackPlatform, _ := New(target)
			if result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{}); err != nil || result.Changed {
				t.Fatalf("update = %+v, %v; want up to date", result, err)
			}
		})
	}
}

// A stack made from a template in a repository records the ref init was given,
// its transport and pin included, and its update re-renders that.
func TestStackInitRecordsTheRepositoryTemplateRefAsGiven(t *testing.T) {
	ctx := context.Background()
	isolateTemplateCache(t)
	githubRemotes(t)
	const ref = "git@github.com:acme/framework.git//templates/stacks/dev@main"
	target := filepath.Join(t.TempDir(), "stack")
	p, _ := New(t.TempDir())
	if _, err := p.StackInit(ctx, ref, target, map[string]string{"project_name": "shop"}, false); err != nil {
		t.Fatalf("StackInit: %v", err)
	}
	want := manifest.Template{Active: ref, AnswersFile: ".copier-answers.stack.yml"}
	if stack := loadStackAt(t, target); stack.Template == nil || *stack.Template != want {
		t.Fatalf("template = %+v, want %+v", stack.Template, want)
	}
	if got := readChainFile(t, filepath.Join(target, "transport.txt")); got != "ssh\n" {
		t.Fatalf("transport.txt = %q, want ssh", got)
	}
	stackPlatform, _ := New(target)
	if result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{}); err != nil || result.Changed {
		t.Fatalf("update = %+v, %v; want up to date", result, err)
	}
	if stack := loadStackAt(t, target); stack.Template == nil || *stack.Template != want {
		t.Fatalf("template after update = %+v, want %+v", stack.Template, want)
	}
}

func TestStackInitColdClonesATemplateAtAFullCommitPin(t *testing.T) {
	isolateTemplateCache(t)
	dir, _ := githubRemotes(t)
	repo := filepath.Join(dir, "framework.git")
	pin := strings.TrimSpace(runGitOutput(t, repo, "rev-parse", "HEAD"))
	mustWriteFile(t, filepath.Join(repo, "templates", "projects", "web", "template", "transport.txt.jinja"), "later\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "later")
	runGit(t, repo, "update-ref", "refs/heads/"+pin, "HEAD")
	ref := "https://github.com/acme/framework.git//templates/stacks/dev@" + pin
	target := filepath.Join(t.TempDir(), "stack")
	p, _ := New(t.TempDir())
	if _, err := p.StackInit(t.Context(), ref, target, map[string]string{"project_name": "shop"}, false); err != nil {
		t.Fatalf("StackInit at full commit pin: %v", err)
	}
	if stack := loadStackAt(t, target); stack.Template == nil || stack.Template.Active != ref {
		t.Fatalf("template = %+v, want %s", stack.Template, ref)
	}
	if got := readChainFile(t, filepath.Join(target, "transport.txt")); got != "https\n" {
		t.Fatalf("transport.txt = %q, want https", got)
	}
	stackPlatform, _ := New(target)
	if result, err := stackPlatform.StackUpdateFromTemplate(t.Context(), StackUpdateTemplateOptions{}); err != nil || result.Changed {
		t.Fatalf("update = %+v, %v; want up to date at the same pin", result, err)
	}
}

// The acceptance case of a product stack template (it was the framework's
// test_native_product_template_chains_the_dev_stack_with_every_input_preset):
// a product's thin template chains a stacks/dev, which chains its
// projects/web host, with every input the product decides preset, so init
// asks nothing. The stack is complete, host files included, and records the
// product template it was made from.
func TestProductStackTemplateChainsTheDevStackWithEveryInputPreset(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	framework := filepath.Join(base, "framework", "templates")
	writeChainTemplate(t, filepath.Join(framework, "projects", "web"), `_subdirectory: template
_templates_suffix: .jinja
_angee:
  kind: stack
  name: web
project_name: {type: str, default: app}
addon_namespace: {type: str, default: app}
repositories: {type: json, default: "[]"}
roots: {type: str, default: ""}
`, map[string]string{
		"manage.py.jinja": "# {{ project_name }} host\n",
		"settings.yaml.jinja": `INSTALLED_APPS:
  - angee.base
{% if roots %}  - {{ roots }}
{% endif %}`,
		"pyproject.toml.jinja": `[project]
name = "{{ project_name }}"
dependencies = [
{% for repository in repositories %}  "{{ repository.name }}",
{% endfor %}]
`,
		"web/package.json.jinja":                `{"name": "{{ project_name }}-web"}` + "\n",
		"src/{{ addon_namespace }}/__init__.py": "",
	})
	writeChainTemplate(t, filepath.Join(framework, "stacks", "dev"), `_subdirectory: template
_templates_suffix: .jinja
_answers_file: .copier-answers.stack.yml
_angee:
  kind: stack
  name: dev
  chain:
    - template: ../../projects/web
      inputs:
        project_name: "${inputs.project_name}"
        addon_namespace: "${inputs.addon_namespace}"
        repositories: "${inputs.repositories}"
        roots: "${inputs.roots}"
project_name: {type: str, default: app}
addon_namespace: {type: str, default: app}
repositories: {type: json, default: "[]"}
roots: {type: str, default: ""}
settings_file: {type: str, default: ""}
`, map[string]string{"angee.yaml.jinja": `version: 1
kind: stack
name: {{ project_name }}
template:
  active: stacks/dev
  answers_file: .copier-answers.stack.yml
sources:
{% for repository in repositories %}  {{ repository.name }}:
    kind: git
    repo: {{ repository.repo|to_json }}
    slot: true
{% endfor %}services:
  django:
    runtime: local
    command: ["python", "manage.py", "runserver"]
{% if settings_file %}    env:
      YAMLCONF_CONFFILE: {{ settings_file|to_json }}
{% endif %}`})
	shop := `{"name": "angee-shop", "ref": "", "repo": "git@github.com:acme/angee-shop.git", "ssh": true}`
	product := writeChainTemplate(t, filepath.Join(base, "product"), fmt.Sprintf(`_subdirectory: template
_answers_file: .copier-answers.product.yml
_angee:
  schema: 1
  kind: stack
  name: shop-dev
  chain:
    - template: %q
      inputs:
        project_name: shop
        addon_namespace: shop
        repositories: '[%s]'
        roots: shop.storefront
        settings_file: workspaces/src/angee-shop/deploy/settings.yaml
`, filepath.Join(framework, "stacks", "dev"), shop), map[string]string{"PRODUCT.md": "The shop's development stack.\n"})

	target := filepath.Join(base, "shop")
	p, _ := New(base)
	if _, err := p.StackInit(ctx, product, target, nil, false); err != nil {
		t.Fatalf("StackInit: %v", err)
	}
	stack := loadStackAt(t, target)
	if stack.Name != "shop" || !stack.Sources["angee-shop"].Slot {
		t.Fatalf("stack = name %q, sources %+v", stack.Name, stack.Sources)
	}
	if got := stack.Services["django"].Env["YAMLCONF_CONFFILE"]; got != "workspaces/src/angee-shop/deploy/settings.yaml" {
		t.Fatalf("YAMLCONF_CONFFILE = %q", got)
	}
	want := manifest.Template{Active: product, AnswersFile: ".copier-answers.product.yml"}
	if stack.Template == nil || *stack.Template != want {
		t.Fatalf("template = %+v, want %+v", stack.Template, want)
	}
	for _, rel := range []string{"PRODUCT.md", "manage.py", "settings.yaml", "pyproject.toml", "web/package.json", "src/shop/__init__.py"} {
		if _, err := os.Stat(filepath.Join(target, rel)); err != nil {
			t.Fatalf("the stack lacks %s: %v", rel, err)
		}
	}
	if got := readChainFile(t, filepath.Join(target, "pyproject.toml")); !strings.Contains(got, `"angee-shop",`) {
		t.Fatalf("pyproject.toml = %q, want the repository as a dependency", got)
	}
	if got := readChainFile(t, filepath.Join(target, "settings.yaml")); !strings.HasSuffix(got, "  - shop.storefront\n") {
		t.Fatalf("settings.yaml = %q, want the root last", got)
	}
	stackPlatform, _ := New(target)
	if result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{}); err != nil || result.Changed {
		t.Fatalf("update = %+v, %v; want up to date", result, err)
	}
}

// A name init resolved from where the command ran is recorded as the name
// when the render itself placed a templates link at the stack root that
// stays inside the stack and resolves to nothing yet, as the framework's
// `templates -> workspaces/src/angee/templates` does before `angee dev`
// cuts the slot: the stack then follows its own slot, as 0.28 did. A link
// that points outside the stack promises nothing, and the path is recorded.
func TestStackInitRecordsANameItsOwnPendingTemplatesLinkWillResolve(t *testing.T) {
	ctx := context.Background()
	isolateTemplateCache(t)
	registry := filepath.Join(t.TempDir(), "registry")
	writeChainTemplate(t, filepath.Join(registry, "templates", "stacks", "other"), chainHostCopier, nil)
	commitTemplateRepo(t, registry)
	t.Setenv(templateRegistryEnv, registry)
	devCopier := "_subdirectory: template\n_templates_suffix: .jinja\n_preserve_symlinks: true\n_angee:\n  kind: stack\n  name: dev\n"
	devFiles := func(marker string) map[string]string {
		return map[string]string{"angee.yaml.jinja": "version: 1\nkind: stack\nname: dev\n", "marker.txt": marker + "\n"}
	}
	for _, tc := range []struct {
		name, link string
		wantName   bool
	}{
		{name: "inside the stack", link: "workspaces/src/angee/templates", wantName: true},
		{name: "outside the stack", link: filepath.Join(t.TempDir(), "missing", "templates")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			framework := filepath.Join(t.TempDir(), "framework")
			dev := writeChainTemplate(t, filepath.Join(framework, "templates", "stacks", "dev"), devCopier, devFiles("checkout"))
			if err := os.Symlink(tc.link, filepath.Join(dev, "template", "templates")); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(t.TempDir(), "stack")
			p, _ := New(framework)
			if _, err := p.StackInit(ctx, "dev", target, nil, false); err != nil {
				t.Fatalf("StackInit: %v", err)
			}
			want := dev
			if tc.wantName {
				want = "stacks/dev"
			}
			if stack := loadStackAt(t, target); stack.Template == nil || stack.Template.Active != want {
				t.Fatalf("template = %+v, want active %s", stack.Template, want)
			}
			if !tc.wantName {
				return
			}
			// The slot is cut, holding a newer stacks/dev: the update follows it.
			writeChainTemplate(t, filepath.Join(target, "workspaces", "src", "angee", "templates", "stacks", "dev"), devCopier, devFiles("slot"))
			if err := os.Symlink("workspaces/src/angee/templates", filepath.Join(target, "workspaces", "src", "angee", "templates", "stacks", "dev", "template", "templates")); err != nil {
				t.Fatal(err)
			}
			stackPlatform, _ := New(target)
			result, err := stackPlatform.StackUpdateFromTemplate(ctx, StackUpdateTemplateOptions{DryRun: true})
			if err != nil || !slices.Contains(result.Changes, "~ files/marker.txt") {
				t.Fatalf("update from the cut slot = %+v, %v; want marker.txt changed", result, err)
			}
		})
	}
}

// The template a render names is the top level of its chain's expansion:
// each level's chain renders first, depth first, then the level itself, its
// layer named after its place (`chain-<i>` below the top, `stack` for the
// top) and rendered below the directory its parent renders into. The last
// layer that renders a manifest path owns its stack document: the top's
// angee.yaml, over the one `other` renders at the same path before it.
func TestStackRenderPlanLayersEachLevelAfterItsChain(t *testing.T) {
	base := t.TempDir()
	manifestFile := map[string]string{"angee.yaml": "version: 1\nkind: stack\nname: x\n"}
	leaf := writeChainTemplate(t, filepath.Join(base, "leaf"), chainHostCopier, manifestFile)
	middle := writeChainTemplate(t, filepath.Join(base, "middle"), "_subdirectory: template\n_angee:\n  kind: stack\n  name: middle\n  chain:\n    - template: ../leaf\n      root: inner\n", manifestFile)
	other := writeChainTemplate(t, filepath.Join(base, "other"), chainHostCopier, manifestFile)
	top := writeChainTemplate(t, filepath.Join(base, "top"), "_subdirectory: template\n_angee:\n  kind: stack\n  name: top\n  chain:\n    - template: ../middle\n      root: outer\n    - template: ../other\n", manifestFile)
	p, _ := New(t.TempDir())
	target := filepath.Join(t.TempDir(), "stack")
	plan, documents, sources, err := p.buildStackRenderPlan(context.Background(), templateSource{Path: top, Ref: top}, target, copierx.Inputs{}, nil, "")
	if err != nil {
		t.Fatalf("buildStackRenderPlan: %v", err)
	}
	type layer struct{ name, template, destRoot string }
	want := []layer{
		{"chain-0-0", leaf, "outer/inner"},
		{"chain-0", middle, "outer"},
		{"chain-1", other, "."},
		{"stack", top, "."},
	}
	got := make([]layer, len(plan.Layers))
	for i, l := range plan.Layers {
		got[i] = layer{l.Name, l.Template, l.DestRoot}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("layers = %+v, want %+v", got, want)
	}
	gotSources := make([]string, len(sources))
	for i, source := range sources {
		gotSources[i] = source.Path
	}
	if want := []string{leaf, middle, other, top}; !slices.Equal(gotSources, want) {
		t.Errorf("sources = %q, want one per layer, in its order: %q", gotSources, want)
	}
	wantDocuments := []stackDocument{
		{Path: "angee.yaml", Template: top},
		{Path: "outer/angee.yaml", Template: middle},
		{Path: "outer/inner/angee.yaml", Template: leaf},
	}
	if !slices.Equal(documents, wantDocuments) {
		t.Errorf("documents = %+v, want %+v", documents, wantDocuments)
	}
}
