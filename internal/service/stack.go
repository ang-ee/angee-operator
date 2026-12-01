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
	templatePath, activeRef, err := p.resolveTemplate(ctx, template, "stack")
	if err != nil {
		return StackInitResult{}, err
	}
	if _, err := copierx.ValidateMetadata(templatePath, "stack"); err != nil {
		return StackInitResult{}, err
	}
	identity, err := stackTemplateIdentity(stackTemplateRef(template, activeRef), templatePath)
	if err != nil {
		return StackInitResult{}, err
	}
	mergedInputs, err := copierx.TemplateInputs(templatePath, copierx.Inputs(inputs))
	if err != nil {
		return StackInitResult{}, err
	}
	if err := canonicalizeRepositoryInputs(template, templatePath, mergedInputs, false); err != nil {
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
	plan, documents, err := p.buildStackRenderPlan(ctx, templatePath, targetPath, mergedInputs, nil, statePath)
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
	for _, document := range documents {
		data, ok := prepared.RenderedDocument(document.Path)
		if !ok {
			return StackInitResult{}, fmt.Errorf("stack template did not render %s", document.Path)
		}
		if filepath.Clean(filepath.Join(targetPath, filepath.FromSlash(document.Path))) == filepath.Clean(manifest.Path(preparedRoot)) {
			stack, err = decodeStackDocument(data)
			if err != nil {
				return StackInitResult{}, fmt.Errorf("load rendered stack %s: %w", document.Path, err)
			}
			if data, err = recordStackTemplate(stack, data, identity); err != nil {
				return StackInitResult{}, fmt.Errorf("record the stack's template in %s: %w", document.Path, err)
			}
		}
		renderedDocuments[document.Path] = data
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

// stackTemplateRef is the template ref a stack records for the ref its init
// was given, once resolveTemplate resolved it to activeRef: activeRef, which
// names a registry template by its kind-qualified name, with the `@<ref>` the
// given ref was pinned to, which activeRef leaves off a name. So a stack made
// from `dev@v1` records `stacks/dev@v1`, and its updates re-render v1, not the
// registry's current template.
func stackTemplateRef(given, activeRef string) string {
	if _, pin := splitTemplateRefPin(given); pin != "" {
		if base, recorded := splitTemplateRefPin(activeRef); recorded == "" {
			return base + "@" + pin
		}
	}
	return activeRef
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

// resolveChainTemplate resolves a stack template's chain entry: a path relative
// to the chaining stack template's own directory when a `copier.yml` lives there (e.g.
// `../../projects/web`), otherwise through the shared resolver, which handles a
// remote ref, an absolute path, or a `stacks/<name>` template in the configured
// template roots. Refs come from the (semi-trusted) template author, so a relative
// `..` escape is deliberate and permitted.
func (p *Platform) resolveChainTemplate(ctx context.Context, stackTemplatePath, ref string) (string, error) {
	if ref != "" && !filepath.IsAbs(ref) && !isRemoteTemplateRef(ref) {
		candidate := filepath.Clean(filepath.Join(stackTemplatePath, filepath.FromSlash(ref)))
		if _, err := os.Stat(filepath.Join(candidate, "copier.yml")); err == nil {
			return candidate, nil
		}
	}
	path, _, err := p.resolveTemplate(ctx, ref, "stack")
	return path, err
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
