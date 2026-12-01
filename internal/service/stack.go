package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ang-ee/angee-operator/internal/copierx"
	"github.com/ang-ee/angee-operator/internal/manifest"
)

type StackInitResult struct {
	Template string `json:"template"`
	Root     string `json:"root"`
}

func (p *Platform) StackInit(ctx context.Context, template string, targetPath string, inputs map[string]string, force bool) (result StackInitResult, err error) {
	defer stackOperation("stack.init", "Stack init").annotate(&err)
	ctx, release, err := p.beginMutation(ctx, "stack")
	if err != nil {
		return StackInitResult{}, err
	}
	defer release()
	if template == "" {
		return StackInitResult{}, &InvalidInputError{Field: "template", Reason: "stack template is required"}
	}
	if targetPath == "" {
		targetPath = p.root
	}
	if !filepath.IsAbs(targetPath) {
		targetPath = filepath.Join(p.root, targetPath)
	}
	source, err := p.resolveTemplateSource(ctx, template, "stack")
	if err != nil {
		return StackInitResult{}, err
	}
	templatePath := source.Path
	if _, err := copierx.ValidateMetadata(templatePath, "stack"); err != nil {
		return StackInitResult{}, err
	}
	mergedInputs, err := copierx.TemplateInputs(templatePath, copierx.Inputs(inputs))
	if err != nil {
		return StackInitResult{}, err
	}
	if err := canonicalizeRepositoryInputs(template, templatePath, mergedInputs, false); err != nil {
		return StackInitResult{}, err
	}
	if err := refuseUndeclaredTemplateInputs(template, templatePath, inputs); err != nil {
		return StackInitResult{}, err
	}
	preparedRoot := expectedStackRoot(targetPath, mergedInputs)
	if !force {
		nonEmpty, err := pathExistsNonEmpty(preparedRoot)
		if err != nil {
			return StackInitResult{}, err
		}
		if nonEmpty {
			hint := "Use --force to overwrite, or `angee stack update` to update it."
			return StackInitResult{}, &OperationError{
				Code:    CodeConflict,
				Cause:   CauseStackRootExists,
				Paths:   []string{preparedRoot},
				Hint:    hint,
				Summary: fmt.Sprintf("%s already exists and is not empty. %s", preparedRoot, hint),
			}
		}
	}
	if err := os.MkdirAll(targetPath, 0o755); err != nil {
		return StackInitResult{}, err
	}
	statePath := renderPlanStatePath(preparedRoot, "stack", "")
	plan, documents, err := p.buildStackRenderPlan(ctx, source, targetPath, mergedInputs, nil, statePath)
	if err != nil {
		return StackInitResult{}, err
	}
	plan.StateRoot = targetPath
	plan.TargetRoot = targetPath
	if len(documents) == 0 {
		return StackInitResult{}, fmt.Errorf("stack template %q rendered no angee.yaml", template)
	}
	prepared, err := copierx.PrepareReconcile(ctx, plan, copierx.ReconcileOptions{Mode: copierx.ReconcileCreate, Overwrite: force})
	if err != nil {
		return StackInitResult{}, err
	}
	defer func() { _ = prepared.Close() }()
	if err := joinRollbackErrors(prepared.VerifyTargetRootPath(), prepared.VerifyStateRootPath); err != nil {
		return StackInitResult{}, err
	}
	renderedDocuments := make(map[string][]byte, len(documents))
	var stack *manifest.Stack
	stackDocument := ""
	for _, document := range documents {
		data, ok := prepared.RenderedDocument(document.Path)
		if !ok {
			return StackInitResult{}, fmt.Errorf("stack template did not render %s", document.Path)
		}
		renderedDocuments[document.Path] = data
		if filepath.Clean(filepath.Join(targetPath, filepath.FromSlash(document.Path))) == filepath.Clean(manifest.Path(preparedRoot)) {
			stack, err = decodeStackDocument(data)
			if err != nil {
				return StackInitResult{}, fmt.Errorf("load rendered stack %s: %w", document.Path, err)
			}
			stackDocument = document.Path
		}
	}
	if stack == nil {
		return StackInitResult{}, fmt.Errorf("stack template rendered no manifest for %s", preparedRoot)
	}
	documentExpectations, err := captureRenderedDocumentExpectations(ctx, prepared.OpenTargetPath, renderedDocuments)
	if err != nil {
		return StackInitResult{}, err
	}
	initialized, err := New(preparedRoot)
	if err != nil {
		return StackInitResult{}, err
	}
	if err := joinRollbackErrors(prepared.VerifyTargetRootPath(), prepared.VerifyStateRootPath); err != nil {
		return StackInitResult{}, err
	}
	rollbackResources, closeResources, verifyResources, err := initialized.stageStackResources(ctx, stack, preparedAbsolutePathOpener(prepared, targetPath))
	if err != nil {
		return StackInitResult{}, err
	}
	defer func() { _ = closeResources() }()
	rollbackFiles, err := prepared.ApplyFiles(ctx)
	if err != nil {
		return StackInitResult{}, joinRollbackErrors(err, rollbackResources)
	}
	// The stack's files, its `templates` link among them, are in place, so
	// the template is recorded by a ref that resolves to it from the stack.
	identity, err := stackTemplateIdentity(recordedStackTemplateRef(source, template, preparedRoot), templatePath)
	if err == nil {
		renderedDocuments[stackDocument], err = recordStackTemplate(stack, renderedDocuments[stackDocument], identity)
	}
	if err != nil {
		return StackInitResult{}, joinRollbackErrors(fmt.Errorf("record the stack's template in %s: %w", stackDocument, err), rollbackFiles, rollbackResources)
	}
	rollbackDocuments, closeDocuments, verifyDocuments, err := applyRenderedDocuments(ctx, prepared.OpenTargetPath, targetPath, renderedDocuments, nil, nil, documentExpectations, false)
	if err != nil {
		return StackInitResult{}, joinRollbackErrors(err, rollbackFiles, rollbackResources)
	}
	defer func() { _ = closeDocuments() }()
	if err := joinRollbackErrors(prepared.VerifyTargetRootPath(), verifyDocuments, verifyResources); err != nil {
		return StackInitResult{}, joinRollbackErrors(err, rollbackDocuments, rollbackFiles, rollbackResources)
	}
	if err := prepared.SaveState(ctx); err != nil {
		return StackInitResult{}, joinRollbackErrors(err, rollbackDocuments, rollbackFiles, rollbackResources)
	}
	return StackInitResult{Template: template, Root: preparedRoot}, nil
}

func expectedStackRoot(targetPath string, inputs map[string]string) string {
	if angeeRoot := inputs["ANGEE_ROOT"]; angeeRoot != "" {
		return manifest.ResolvePath(targetPath, angeeRoot)
	}
	return targetPath
}

func pathExistsNonEmpty(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	if err == nil {
		return len(entries) > 0, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// recordedStackTemplateRef is the ref a stack records for source, the
// template its init resolved given: a ref that resolves to the same template
// again from the stack's root, as `stack update --template` resolves it.
//
//   - A repository or GitHub URL ref names its checkout: recorded as given.
//   - A registry name: recorded with its kind and the pin it was given
//     (`dev@v1` is `stacks/dev@v1`). An unpinned one resolves locally first,
//     so when a local template answers it from the stack's root and is not
//     this one, the registry template is recorded by its repository ref.
//   - A local template: its name when the name resolves from the stack's
//     root to this directory (through the stack's `templates` link, say),
//     else its absolute path.
func recordedStackTemplateRef(source templateSource, given, stackRoot string) string {
	switch {
	case source.Registry:
		base, pin := splitTemplateRefPin(given)
		if pin == "" {
			if local := localTemplate(stackRoot, "", base, source.Ref); local != "" && resolvedPath(local) != resolvedPath(source.Path) {
				return source.repositoryRef()
			}
			return source.Ref
		}
		return source.Ref + "@" + pin
	case source.Checkout != "", filepath.IsAbs(given):
		return source.Ref
	}
	if local := localTemplate(stackRoot, "", given, source.Ref); local != "" && resolvedPath(local) == resolvedPath(source.Path) {
		return source.Ref
	}
	return source.Path
}

// stackTemplateIdentity is the template block the operator records in a
// stack's manifest: ref, the template its init or update rendered, and the
// answers file that template's Copier writes. When that template chains
// others, the stack's manifest may be one a chained template renders, which
// names itself; the stack records the template the command named, so `stack
// update --template` re-renders it, its chain with it.
func stackTemplateIdentity(ref, templatePath string) (manifest.Template, error) {
	answersFile, err := copierx.AnswersFile(templatePath)
	if err != nil {
		return manifest.Template{}, err
	}
	return manifest.Template{Active: ref, AnswersFile: answersFile}, nil
}

// recordStackTemplate sets the rendered stack's template block to identity
// and returns the manifest to write: rendered as it is when the template
// rendered that block, else the stack marshalled with it.
func recordStackTemplate(stack *manifest.Stack, rendered []byte, identity manifest.Template) ([]byte, error) {
	if stack.Template != nil && *stack.Template == identity {
		return rendered, nil
	}
	stack.Template = &identity
	return manifest.Marshal(stack)
}

// resolveChainTemplate resolves a chain entry's ref for parent, the template
// that chains it: a path relative to parent's directory when a `copier.yml`
// lives there (`../../projects/web`), otherwise through the shared resolver,
// which takes a name, a repository or GitHub URL, or an absolute path.
//
// A template fetched from a repository is confined to it. Its relative refs
// must stay inside its checkout, symlinks resolved, and it chains no local
// template by absolute path or local repository (file://): what it reaches
// on the machine is what a name resolves to, as for the stack's own refs. A
// local template's relative refs may leave its directory, as `..` does in
// the templates the user keeps.
func (p *Platform) resolveChainTemplate(ctx context.Context, parent templateSource, ref string) (templateSource, error) {
	fromRepository := parent.Checkout != ""
	if ref != "" && !filepath.IsAbs(ref) && !isRemoteTemplateRef(ref) {
		candidate := filepath.Clean(filepath.Join(parent.Path, filepath.FromSlash(ref)))
		if _, err := os.Stat(filepath.Join(candidate, "copier.yml")); err == nil {
			if fromRepository && !pathInside(resolvedPath(parent.Checkout), resolvedPath(candidate)) {
				return templateSource{}, fmt.Errorf("%q leaves the repository the template chaining it was fetched from", ref)
			}
			child := parent
			child.Path, child.Ref = candidate, ref
			return child, nil
		}
	}
	if fromRepository {
		if filepath.IsAbs(ref) {
			return templateSource{}, fmt.Errorf("%q is a local path, which a template fetched from a repository cannot chain", ref)
		}
		base, _ := splitTemplateRefPin(ref)
		if repoURL, _, ok, err := splitRepositoryTemplateRef(base); err == nil && ok {
			if transport, _ := templateTransport(repoURL, ""); transport == templateLocal {
				return templateSource{}, fmt.Errorf("%q is a local repository, which a template fetched from a repository cannot chain: give it over https or ssh", ref)
			}
		}
	}
	return p.resolveTemplateSource(ctx, ref, "stack")
}

// pathInside reports whether path is root or below it, compared as written.
func pathInside(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

func (p *Platform) StackUpdate(ctx context.Context) (err error) {
	defer stackOperation("stack.update", "Stack update").annotate(&err)
	ctx, release, err := p.beginMutation(ctx, "stack")
	if err != nil {
		return err
	}
	defer release()
	_, err = p.StackPrepare(ctx)
	return err
}

func (p *Platform) StackDestroy(ctx context.Context, purge bool) error {
	ctx, release, err := p.beginMutation(ctx, "stack")
	if err != nil {
		return err
	}
	defer release()
	if err := p.StackDown(ctx); err != nil {
		return err
	}
	for _, name := range []string{"docker-compose.yaml", "process-compose.yaml"} {
		if err := os.Remove(filepath.Join(p.root, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if purge {
		for _, name := range []string{"workspaces", "sources", "volumes", "run"} {
			if err := os.RemoveAll(filepath.Join(p.root, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Platform) EmptyStack(name string) *manifest.Stack {
	return &manifest.Stack{Version: manifest.VersionCurrent, Kind: manifest.KindStack, Name: name}
}
