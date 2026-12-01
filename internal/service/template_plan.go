package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/ang-ee/angee-operator/internal/copierx"
	"github.com/ang-ee/angee-operator/internal/manifest"
	"github.com/ang-ee/angee-operator/internal/substitute"
)

type stackDocument struct {
	Path     string
	Template string
}

type workspaceRenderPlan struct {
	Plan    copierx.RenderPlan
	cleanup []func() error
}

func (p *workspaceRenderPlan) Close() error {
	var result error
	for index := len(p.cleanup) - 1; index >= 0; index-- {
		if err := p.cleanup[index](); err != nil && result == nil {
			result = err
		}
	}
	p.cleanup = nil
	return result
}

// buildWorkspaceRenderPlan plans the render of a workspace template into its
// directory. A workspace template renders only its own files: it chains no
// stack template (#110).
func (p *Platform) buildWorkspaceRenderPlan(workspacePath, templatePath string, metadata copierx.Metadata, inputs map[string]string, workspaceName string, allocations map[string]int, sources map[string]manifest.WorkspaceSource, declaredSources map[string]manifest.Source, statePath string) (workspaceRenderPlan, error) {
	var templateCleanups []func() error
	success := false
	defer func() {
		if success {
			return
		}
		for index := len(templateCleanups) - 1; index >= 0; index-- {
			_ = templateCleanups[index]()
		}
	}()
	renderInputs := copierx.Inputs{}
	for key, value := range inputs {
		renderInputs[key] = value
	}
	renderInputs["workspace_name"] = workspaceName
	for pool, port := range allocations {
		renderInputs["alloc_"+pool] = fmt.Sprint(port)
	}
	mergedOuter, err := copierx.TemplateInputs(templatePath, renderInputs)
	if err != nil {
		return workspaceRenderPlan{}, err
	}
	layers := []copierx.RenderLayer{{Name: "workspace", Template: templatePath, Inputs: mergedOuter}}
	allowedSymlinkParents := make(map[string]*copierx.TrustedRoot)
	for _, source := range sources {
		declared, ok := declaredSources[source.Source]
		if !ok || declared.Kind != "local" || source.Subpath == "" || source.Subpath == "." {
			continue
		}
		target, err := filepath.EvalSymlinks(p.sourcePath(source.Source, declared))
		if err != nil {
			return workspaceRenderPlan{}, fmt.Errorf("resolve local workspace source %q: %w", source.Source, err)
		}
		target, err = filepath.Abs(target)
		if err != nil {
			return workspaceRenderPlan{}, fmt.Errorf("resolve local workspace source %q: %w", source.Source, err)
		}
		trusted, err := copierx.OpenTrustedRoot(filepath.Clean(target))
		if err != nil {
			return workspaceRenderPlan{}, fmt.Errorf("open local workspace source %q: %w", source.Source, err)
		}
		templateCleanups = append(templateCleanups, trusted.Close)
		allowedSymlinkParents[filepath.ToSlash(filepath.Clean(source.Subpath))] = trusted
	}
	protectedPaths := make([]string, 0, len(metadata.Persist))
	for _, name := range sortedKeys(metadata.Persist) {
		if subpath := metadata.Persist[name].Subpath; subpath != "" {
			protectedPaths = append(protectedPaths, filepath.ToSlash(filepath.Clean(filepath.FromSlash(subpath))))
		}
	}
	success = true
	return workspaceRenderPlan{
		Plan: copierx.RenderPlan{
			Target: workspacePath, TargetRoot: p.root, StateRoot: p.root, StatePath: statePath, Layers: layers, AllowedSymlinkParents: allowedSymlinkParents, ProtectedPaths: protectedPaths,
		},
		cleanup: templateCleanups,
	}, nil
}

// buildStackRenderPlan plans a stack render of source, the template the
// command names. inputs holds every input of the render. recorded holds those
// a template update replays from the stack's copier answers; stack init
// passes none. It returns the plan, the stack documents it renders, and the
// template of each layer, for prepareTemplateRender to check again.
//
// source is the outermost level of its chain (stackChainExpansion.expand),
// rendered as the layer `stack` straight into target, after every template
// it chains, whose layers are `chain-<index>`. Only the answers recorded to
// its own path inputs are taken as they are (#121), by it and by every level
// that inherits them unchanged: copier recorded them already resolved. Any
// other recorded answer is the value as given, and an input a chain entry
// sets is new to that level: both are resolved for it, as at init.
func (p *Platform) buildStackRenderPlan(ctx context.Context, source templateSource, target string, inputs, recorded copierx.Inputs, statePath string) (copierx.RenderPlan, []stackDocument, []templateSource, error) {
	stackPathInputs, err := copierx.PathInputNames(source.Path)
	if err != nil {
		return copierx.RenderPlan{}, nil, nil, err
	}
	resolved := copierx.Inputs{}
	for key, value := range recorded {
		if stackPathInputs[key] {
			resolved[key] = value
		}
	}
	top := source.Ref
	if top == "" {
		top = source.Path
	}
	expansion := &stackChainExpansion{platform: p, target: target, documents: map[string]stackDocument{}}
	if err := expansion.expand(ctx, stackChainLevel{
		source:     source,
		trail:      []string{top},
		identities: []templateIdentity{source.identity()},
		inputs:     inputs,
		resolved:   resolved,
		layer:      "stack",
		chain:      "chain",
	}); err != nil {
		return copierx.RenderPlan{}, nil, nil, err
	}
	layers, documents, sources := expansion.layers, expansion.documents, expansion.sources

	documentPaths := make([]string, 0, len(documents))
	stackDocuments := make([]stackDocument, 0, len(documents))
	for path := range documents {
		documentPaths = append(documentPaths, path)
	}
	sort.Strings(documentPaths)
	for _, path := range documentPaths {
		stackDocuments = append(stackDocuments, documents[path])
	}
	return copierx.RenderPlan{
		Target:    target,
		StatePath: statePath,
		Layers:    layers,
		Documents: documentPaths,
	}, stackDocuments, sources, nil
}

// prepareTemplateRender renders plan, whose layers are sources' templates,
// after checking once more that every template it renders from a checkout of
// the template cache is still inside it (templateSource.confined,
// cacheCheckout). The render reads
// each layer's directory as a plain path, so the check made when the
// template was resolved is repeated just before the render reads it, and
// both hold the lock of every checkout the templates came from
// (withCheckoutLock), as the checkout's refresh does: another angee process
// sharing the template cache cannot refresh a checkout between the check
// and the read. The locks are taken in sorted order, and nothing takes
// another lock under them.
func prepareTemplateRender(ctx context.Context, plan copierx.RenderPlan, sources []templateSource, opts copierx.ReconcileOptions) (prepared *copierx.PreparedReconcile, err error) {
	var checkouts []string
	for _, source := range sources {
		if checkout := source.cacheCheckout(); checkout != "" {
			checkouts = append(checkouts, checkout)
		}
	}
	slices.Sort(checkouts)
	err = withCheckoutLocks(ctx, slices.Compact(checkouts), templateCheckoutNoun, func() error {
		for _, source := range sources {
			if err := source.confined(); err != nil {
				return err
			}
		}
		prepared, err = copierx.PrepareReconcile(ctx, plan, opts)
		return err
	})
	return prepared, err
}

// resolveUnrecordedPathInputs resolves a render's path inputs with
// copierx.ResolvePathInputs, except those in recorded: copier recorded them at
// an earlier render, already relative to ANGEE_ROOT. Resolving one again would
// read it as relative to destDir and move it up a level on every update (#121).
// Only the keys of recorded are consulted.
func resolveUnrecordedPathInputs(templatePath string, inputs, recorded copierx.Inputs, destDir string) (copierx.Inputs, error) {
	unrecorded := make(copierx.Inputs, len(inputs))
	for key, value := range inputs {
		if _, ok := recorded[key]; !ok {
			unrecorded[key] = value
		}
	}
	resolved, err := copierx.ResolvePathInputs(templatePath, unrecorded, destDir, inputs["ANGEE_ROOT"])
	if err != nil {
		return nil, err
	}
	out := maps.Clone(inputs)
	maps.Copy(out, resolved)
	return out, nil
}

// maxStackChainDepth bounds how deep stack templates may chain below the one a
// render names. A product stack over a framework stack over its project host
// is two levels deep; a chain deeper than this is refused as a likely mistake.
const maxStackChainDepth = 8

// stackChainLevel is a stack template whose `_angee.chain` is expanded into
// render layers: the template a render names, or one chained below it.
type stackChainLevel struct {
	// source is the template, and where it came from.
	source templateSource
	// trail names the templates from the outermost down to this one, each by
	// its ref as written.
	trail []string
	// identities holds the identity (templateSource.identity) of each
	// template on trail, which a chained template must not repeat.
	identities []templateIdentity
	// inputs are the template's merged inputs before path resolution: what
	// its chain entries substitute, and what each template it chains inherits.
	inputs copierx.Inputs
	// resolved holds the inputs whose values an earlier render already
	// resolved as paths. Only its keys are read.
	resolved copierx.Inputs
	// destRoot is the directory the template renders into, relative to the
	// render target.
	destRoot string
	// layer names the template's own layer, and chain the layers of the
	// templates it chains, `<chain>-<index>`: `stack` and `chain` for the
	// template a render names, the layer's own name below it.
	layer, chain string
}

// stackChainExpansion collects the layers and stack documents of a stack
// template's chain, in render order.
type stackChainExpansion struct {
	platform  *Platform
	target    string
	layers    []copierx.RenderLayer
	sources   []templateSource
	documents map[string]stackDocument
}

// stackChainError is a template in a stack template's chain that could not be
// planned, named by the chain that reaches it, once however deep it is.
type stackChainError struct {
	trail []string
	err   error
}

func (e *stackChainError) Error() string {
	return fmt.Sprintf("stack template chain %s: %v", strings.Join(e.trail, " -> "), e.err)
}

func (e *stackChainError) Unwrap() error { return e.err }

// expand appends level's layers: those of each template it chains, in
// entry order, then its own, so a template renders after its chain and a
// later layer overwrites an earlier one's files. A chained template is a
// level of its own, expanded the same way: it inherits every input of level,
// its entry's inputs override them, and its own defaults fill the rest; its
// relative refs resolve against its own directory (resolveChainTemplate), its
// `chain_root` and an entry's `root` against the directory it renders into.
func (e *stackChainExpansion) expand(ctx context.Context, level stackChainLevel) error {
	metadata, err := copierx.ReadMetadata(level.source.Path)
	if err != nil {
		return &stackChainError{trail: level.trail, err: err}
	}
	subCtx := substitute.Context{Inputs: level.inputs}
	chainRoot := metadata.ChainRoot
	if chainRoot != "" {
		if chainRoot, err = substitute.Resolve(chainRoot, subCtx); err != nil {
			return &stackChainError{trail: level.trail, err: fmt.Errorf("chain_root: %w", err)}
		}
	}
	for index, entry := range metadata.Chain {
		if entry.Template == "" {
			continue
		}
		trail := append(slices.Clone(level.trail), entry.Template)
		fail := func(err error) error { return &stackChainError{trail: trail, err: err} }
		templateRef, err := substitute.Resolve(entry.Template, subCtx)
		if err != nil {
			return fail(err)
		}
		trail[len(trail)-1] = templateRef
		chained, err := e.platform.resolveChainTemplate(ctx, level.source, templateRef)
		if err != nil {
			return fail(err)
		}
		identity := chained.identity()
		if slices.Contains(level.identities, identity) {
			return fail(fmt.Errorf("reaches %q again", templateRef))
		}
		if len(trail)-1 > maxStackChainDepth {
			return fail(fmt.Errorf("is deeper than %d templates", maxStackChainDepth))
		}
		chainTemplate := chained.Path
		// The entry's inputs, substituted against level's, are new to this
		// layer. A repository list among them is read as --repository reads
		// one, and refused when the chained template takes no such list.
		set := copierx.Inputs{}
		for key, value := range entry.Inputs {
			resolved, err := substitute.Resolve(value, subCtx)
			if err != nil {
				return fail(fmt.Errorf("input %q: %w", key, err))
			}
			set[key] = resolved
		}
		if err := canonicalizeRepositoryInputs(templateRef, chainTemplate, set, false); err != nil {
			return fail(err)
		}
		renderInputs := maps.Clone(level.inputs)
		maps.Copy(renderInputs, set)
		resolved := copierx.Inputs{}
		for key, value := range level.resolved {
			if _, isSet := set[key]; !isSet {
				resolved[key] = value
			}
		}
		destRoot := chainRoot
		if entry.Root != "" {
			if destRoot, err = substitute.Resolve(entry.Root, subCtx); err != nil {
				return fail(fmt.Errorf("root: %w", err))
			}
		}
		layerRoot := filepath.Join(level.destRoot, filepath.FromSlash(destRoot))
		merged, err := copierx.TemplateInputs(chainTemplate, renderInputs)
		if err != nil {
			return fail(fmt.Errorf("inputs: %w", err))
		}
		// A list among its own defaults is read the same way; one it inherits
		// without declaring it is passed on as it is.
		if err := canonicalizeRepositoryInputs(templateRef, chainTemplate, merged, true); err != nil {
			return fail(err)
		}
		layer := fmt.Sprintf("%s-%d", level.chain, index)
		if err := e.expand(ctx, stackChainLevel{
			source:     chained,
			trail:      trail,
			identities: append(slices.Clone(level.identities), identity),
			inputs:     merged,
			resolved:   resolved,
			destRoot:   layerRoot,
			layer:      layer,
			chain:      layer,
		}); err != nil {
			return err
		}
	}
	return e.appendLayer(level)
}

// appendLayer appends level's own layer, rendered into its destRoot with its
// inputs, the path inputs among them resolved but for those an earlier
// render resolved (resolveUnrecordedPathInputs), and the stack document it
// renders. The last layer to render a manifest path owns that document, as
// it owns the file: a template's own over its chain's, a later entry's over
// an earlier one's.
func (e *stackChainExpansion) appendLayer(level stackChainLevel) error {
	fail := func(err error) error { return &stackChainError{trail: level.trail, err: err} }
	dest := filepath.Join(e.target, level.destRoot)
	inputs, err := resolveUnrecordedPathInputs(level.source.Path, level.inputs, level.resolved, dest)
	if err != nil {
		return fail(fmt.Errorf("inputs: %w", err))
	}
	e.layers = append(e.layers, copierx.RenderLayer{
		Name:     level.layer,
		Template: level.source.Path,
		DestRoot: filepath.ToSlash(filepath.Clean(level.destRoot)),
		Inputs:   inputs,
	})
	e.sources = append(e.sources, level.source)
	if emitsStackManifest(level.source.Path) {
		path, err := stackDocumentPath(e.target, dest, level.inputs)
		if err != nil {
			return fail(fmt.Errorf("manifest: %w", err))
		}
		e.documents[path] = stackDocument{Path: path, Template: level.source.Path}
	}
	return nil
}

func stackDocumentPath(planTarget, layerTarget string, inputs copierx.Inputs) (string, error) {
	path := manifest.Path(expectedStackRoot(layerTarget, inputs))
	rel, err := filepath.Rel(planTarget, path)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || len(rel) >= 3 && rel[:3] == "../" {
		return "", fmt.Errorf("rendered manifest %q escapes target %q", path, planTarget)
	}
	return rel, nil
}

func emitsStackManifest(templatePath string) bool {
	configRoot := filepath.Join(templatePath, "template")
	found := false
	_ = filepath.WalkDir(configRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || found || entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if name == "angee.yaml" || name == "angee.yaml.jinja" {
			found = true
		}
		return nil
	})
	if found {
		return true
	}
	// Templates may set a non-default _subdirectory. A complete walk is cheap
	// relative to rendering and keeps document detection independent of it.
	_ = filepath.WalkDir(templatePath, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || found || entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if name == "angee.yaml" || name == "angee.yaml.jinja" {
			found = true
		}
		return nil
	})
	return found
}

func renderPlanStatePath(root, kind, name string) string {
	if name == "" {
		return filepath.Join(root, "run", "template-state", kind+".json")
	}
	return filepath.Join(root, "run", "template-state", kind, name+".json")
}

type parentStackTransaction struct {
	guard      *copierx.GuardedPath
	before     []byte
	mode       fs.FileMode
	existed    bool
	written    bool
	rolledBack bool
}

func openParentStackTransaction(root string, allowMissing bool) (*parentStackTransaction, *manifest.Stack, error) {
	guard, err := copierx.OpenGuardedPath("", root, "angee.yaml", nil)
	if err != nil {
		return nil, nil, err
	}
	data, info, exists, err := guard.ReadRegularFile()
	if err != nil {
		_ = guard.Close()
		return nil, nil, err
	}
	tx := &parentStackTransaction{guard: guard, before: append([]byte(nil), data...), existed: exists}
	if exists {
		tx.mode = info.Mode()
		stack, err := decodeStackDocument(data)
		if err != nil {
			_ = guard.Close()
			return nil, nil, err
		}
		return tx, stack, nil
	}
	if !allowMissing {
		_ = guard.Close()
		return nil, nil, fmt.Errorf("stack manifest %q does not exist", manifest.Path(root))
	}
	return tx, nil, nil
}

func (t *parentStackTransaction) Save(stack *manifest.Stack) error {
	if t == nil || t.guard == nil {
		return fmt.Errorf("parent stack transaction is closed")
	}
	current, info, exists, err := t.guard.ReadRegularFile()
	if err != nil {
		return err
	}
	if exists != t.existed || exists && (!bytes.Equal(current, t.before) || info.Mode().Perm() != t.mode.Perm()) {
		return fmt.Errorf("parent stack manifest changed during template reconciliation")
	}
	data, err := manifest.Marshal(stack)
	if err != nil {
		return err
	}
	if err := t.guard.WriteFile(data, 0o644); err != nil {
		return err
	}
	t.written = true
	return nil
}

func (t *parentStackTransaction) Rollback() error {
	if t == nil || t.guard == nil || !t.written || t.rolledBack {
		return nil
	}
	t.rolledBack = true
	if t.existed {
		return t.guard.WriteFile(t.before, t.mode.Perm())
	}
	if err := t.guard.RemoveAll(); err != nil {
		return err
	}
	return t.guard.RemoveMissingParents()
}

func (t *parentStackTransaction) VerifyRootPath(root string) error {
	if t == nil || t.guard == nil {
		return fmt.Errorf("parent stack transaction is closed")
	}
	return t.guard.VerifyParentPathIdentity(root)
}

func (t *parentStackTransaction) VerifyPreparedRoot(root string, prepared *copierx.PreparedReconcile) error {
	if t == nil || t.guard == nil {
		return fmt.Errorf("parent stack transaction is closed")
	}
	return prepared.VerifyRootCapability(root, t.guard)
}

func (t *parentStackTransaction) Close() error {
	if t == nil || t.guard == nil {
		return nil
	}
	guard := t.guard
	t.guard = nil
	return guard.Close()
}

type guardedPathOpener func(string) (*copierx.GuardedPath, error)

func joinRollbackErrors(primary error, rollbacks ...func() error) error {
	errs := []error{primary}
	for _, rollback := range rollbacks {
		if rollback != nil {
			errs = append(errs, rollback())
		}
	}
	return errors.Join(errs...)
}

func targetPathOpener(targetRoot, target string, allowedSymlinkParents map[string]*copierx.TrustedRoot) guardedPathOpener {
	return func(rel string) (*copierx.GuardedPath, error) {
		return copierx.OpenGuardedPath(targetRoot, target, rel, allowedSymlinkParents)
	}
}

func preparedAbsolutePathOpener(prepared *copierx.PreparedReconcile, target string) func(string) (*copierx.GuardedPath, error) {
	return func(path string) (*copierx.GuardedPath, error) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		// A path strictly inside the render target is opened through the prepared
		// target root so it shares the transaction's guards. rel == "." means the
		// path IS the target root itself — e.g. a `framework` local source at the
		// repo root, which is the render target in the repo layout — and the root
		// is not a child the target capability can open, so fall back to the
		// absolute opener just like an escaping (rel == "..") path.
		rel, err := filepath.Rel(target, abs)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return prepared.OpenTargetPath(filepath.ToSlash(rel))
		}
		return openAbsoluteGuardedPath(abs)
	}
}

func readStackDocumentExpectation(openPath guardedPathOpener, rel string) (*manifest.Stack, renderedDocumentExpectation, error) {
	path, err := openPath(rel)
	if err != nil {
		return nil, renderedDocumentExpectation{}, err
	}
	defer func() { _ = path.Close() }()
	data, info, exists, err := path.ReadRegularFile()
	expectation := renderedDocumentExpectation{Data: data, Info: info, Exists: exists}
	if err != nil || !exists {
		return nil, expectation, err
	}
	stack, err := decodeStackDocument(data)
	if err != nil {
		return nil, expectation, err
	}
	return stack, expectation, nil
}

func readStackDocument(openPath guardedPathOpener, rel string) (*manifest.Stack, []byte, bool, error) {
	stack, expectation, err := readStackDocumentExpectation(openPath, rel)
	return stack, expectation.Data, expectation.Exists, err
}

func readGuardedStackDocument(targetRoot, target, rel string, allowedSymlinkParents map[string]*copierx.TrustedRoot) (*manifest.Stack, []byte, bool, error) {
	return readStackDocument(targetPathOpener(targetRoot, target, allowedSymlinkParents), rel)
}

type renderedDocumentBackup struct {
	path    string
	data    []byte
	mode    fs.FileMode
	existed bool
	dest    *copierx.GuardedPath
}

type renderedDocumentExpectation struct {
	Data   []byte
	Info   fs.FileInfo
	Exists bool
}

func captureRenderedDocumentExpectations(ctx context.Context, openPath guardedPathOpener, documents map[string][]byte) (map[string]renderedDocumentExpectation, error) {
	expectations := make(map[string]renderedDocumentExpectation, len(documents))
	for _, rel := range sortedKeys(documents) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dest, err := openPath(rel)
		if err != nil {
			return nil, err
		}
		data, info, exists, err := dest.ReadRegularFile()
		_ = dest.Close()
		if err != nil {
			return nil, err
		}
		expectations[rel] = renderedDocumentExpectation{Data: data, Info: info, Exists: exists}
	}
	return expectations, nil
}

func applyRenderedDocuments(ctx context.Context, openPath guardedPathOpener, publicTarget string, documents map[string][]byte, deletions map[string]bool, modes map[string]fs.FileMode, expectations map[string]renderedDocumentExpectation, dryRun bool) (func() error, func() error, func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	if dryRun {
		noop := func() error { return nil }
		return noop, noop, noop, nil
	}
	paths := make([]string, 0, len(documents))
	seen := make(map[string]bool, len(documents))
	for path := range documents {
		paths = append(paths, path)
		seen[path] = true
	}
	for path, deleted := range deletions {
		if deleted && !seen[path] {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	journal := make([]renderedDocumentBackup, 0, len(paths))
	closeGuards := func() error {
		var result error
		for index := range journal {
			if err := journal[index].dest.Close(); err != nil && result == nil {
				result = err
			}
		}
		return result
	}
	rolledBack := false
	rollback := func() error {
		if rolledBack {
			return nil
		}
		rolledBack = true
		defer func() { _ = closeGuards() }()
		var result error
		for index := len(journal) - 1; index >= 0; index-- {
			entry := journal[index]
			if entry.existed {
				if err := entry.dest.WriteFile(entry.data, entry.mode.Perm()); err != nil && result == nil {
					result = err
				}
			} else {
				if err := entry.dest.RemoveAll(); err != nil && !os.IsNotExist(err) && result == nil {
					result = err
				}
				if err := entry.dest.RemoveMissingParents(); err != nil && result == nil {
					result = err
				}
			}
		}
		return result
	}
	fail := func(primary error) (func() error, func() error, func() error, error) {
		return nil, nil, nil, joinRollbackErrors(primary, rollback)
	}
	for _, rel := range paths {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if filepath.IsAbs(rel) {
			return fail(fmt.Errorf("rendered document path %q must be relative", rel))
		}
		dest, err := openPath(rel)
		if err != nil {
			return fail(fmt.Errorf("rendered document path %q: %w", rel, err))
		}
		entry := renderedDocumentBackup{path: rel, dest: dest}
		data, info, exists, err := dest.ReadRegularFile()
		if err == nil && exists {
			entry.data = data
			entry.mode = info.Mode()
			entry.existed = true
		} else if err != nil {
			return fail(errors.Join(err, dest.Close()))
		}
		if expected, ok := expectations[rel]; ok && (exists != expected.Exists || exists && (!bytes.Equal(data, expected.Data) || expected.Info != nil && !os.SameFile(expected.Info, info))) {
			return fail(errors.Join(fmt.Errorf("rendered document %q changed after its merge was prepared", rel), dest.Close()))
		}
		if err := ctx.Err(); err != nil {
			return fail(errors.Join(err, dest.Close()))
		}
		journal = append(journal, entry)
		if deletions[rel] {
			if err := dest.RemoveAll(); err != nil {
				return fail(err)
			}
			continue
		}
		mode := fs.FileMode(0o644)
		if configured := modes[rel]; configured != 0 {
			mode = configured
		}
		if err := dest.WriteFile(documents[rel], mode); err != nil {
			return fail(err)
		}
	}
	verifyPublicPaths := func() error {
		var result error
		for _, entry := range journal {
			path := filepath.Join(publicTarget, filepath.FromSlash(entry.path))
			var err error
			if deletions[entry.path] {
				err = entry.dest.VerifyPathAbsent(path)
			} else {
				err = entry.dest.VerifyPathIdentity(path)
			}
			if err != nil {
				result = errors.Join(result, err)
			}
		}
		return result
	}
	return rollback, closeGuards, verifyPublicPaths, nil
}
