package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ang-ee/angee-operator/api"
	"github.com/ang-ee/angee-operator/internal/copierx"
	"github.com/ang-ee/angee-operator/internal/fslock"
	gitx "github.com/ang-ee/angee-operator/internal/git"
	"github.com/ang-ee/angee-operator/internal/logctx"
	"github.com/ang-ee/angee-operator/internal/manifest"
	mountx "github.com/ang-ee/angee-operator/internal/mount"
	"github.com/ang-ee/angee-operator/internal/runtime"
	"github.com/ang-ee/angee-operator/internal/runtime/compose"
	"github.com/ang-ee/angee-operator/internal/runtime/edge"
	"github.com/ang-ee/angee-operator/internal/runtime/proccompose"
	"github.com/ang-ee/angee-operator/internal/secrets"
	"github.com/ang-ee/angee-operator/internal/substitute"
	"github.com/ang-ee/angee-operator/internal/vcs"
	"github.com/ang-ee/angee-operator/internal/vcs/jjdriver"
	"gopkg.in/yaml.v3"
)

type Platform struct {
	root            string
	composeBackend  runtime.Backend
	procBackend     runtime.Backend
	portUnavailable func(int) bool
	slotDrivers     func(vcs.Slot) vcs.Driver                   // nil selects slotDriver's default
	jjProbe         func(context.Context) jjdriver.Capabilities // nil probes this machine (jjdriver.Probe)
	migrateFault    func(step string) error                     // a test's failure after a migrate step; nil fails none
	// templateResolved is a test's step after a template resolves, before
	// anything renders it, standing for another process that refreshes the
	// shared template cache meanwhile; nil does nothing.
	templateResolved func(templateSource)
	jobOutput        *jobOutputSink
	interactive      bool
	jobRunsMu        sync.RWMutex
	jobRuns          map[string]api.JobRunOperation
	activeJobRun     bool
	jobRunStacks     map[string]*manifest.Stack
	jobRunCompiled   map[string]*CompiledStack
	jobRunOrder      []string
	detachedContext  context.Context
	mutationLease    chan struct{}
}

// Option configures a Platform.
type Option func(*Platform)

// WithJobOutput configures a best-effort sink for live manual-job output.
// Platforms used directly by the CLI intentionally leave this unset and
// continue returning buffered output for the CLI to print once.
func WithJobOutput(writer io.Writer) Option {
	return func(platform *Platform) {
		platform.jobOutput = newJobOutputSink(writer)
	}
}

// WithInteractive controls whether git may use interactive credential and SSH
// prompts. Platforms are non-interactive by default.
func WithInteractive(interactive bool) Option {
	return func(platform *Platform) {
		platform.interactive = interactive
	}
}

// WithDetachedContext owns work that survives a transport request and is
// cancelled with its hosting daemon.
func WithDetachedContext(ctx context.Context) Option {
	return func(platform *Platform) { platform.detachedContext = ctx }
}

type CompiledStack struct {
	Compose        compose.File
	ProcessCompose proccompose.File
	SecretEnvVars  map[string]string
}

func New(root string, options ...Option) (*Platform, error) {
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		root = cwd
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	platform := &Platform{root: abs, composeBackend: compose.NewBackend(), procBackend: proccompose.NewBackend(), portUnavailable: hostPortUnavailable, jobRuns: map[string]api.JobRunOperation{}, jobRunStacks: map[string]*manifest.Stack{}, jobRunCompiled: map[string]*CompiledStack{}, mutationLease: make(chan struct{}, 1)}
	platform.mutationLease <- struct{}{}
	for _, option := range options {
		option(platform)
	}
	return platform, nil
}

type mutationLeaseContextKey struct{}

func (p *Platform) beginMutation(ctx context.Context, field string) (context.Context, func(), error) {
	if owner, ok := ctx.Value(mutationLeaseContextKey{}).(*Platform); ok && owner == p {
		return ctx, func() {}, nil
	}
	select {
	case <-p.mutationLease:
		return context.WithValue(ctx, mutationLeaseContextKey{}, p), func() { p.mutationLease <- struct{}{} }, nil
	default:
		return ctx, nil, mutationBusyError("another stack mutation is active")
	}
}

func NewWithBackends(root string, composeBackend, procBackend runtime.Backend) (*Platform, error) {
	p, err := New(root)
	if err != nil {
		return nil, err
	}
	if composeBackend != nil {
		p.composeBackend = composeBackend
	}
	if procBackend != nil {
		p.procBackend = procBackend
	}
	return p, nil
}

func (p *Platform) Root() string {
	return p.root
}

func (p *Platform) gitClient() gitx.Client {
	client := gitx.New()
	client.NonInteractive = !p.interactive
	return client
}

func (p *Platform) LoadStack() (*manifest.Stack, error) {
	stack, err := manifest.LoadFile(manifest.Path(p.root))
	if err != nil {
		// A missing manifest is the normal "you are not in a stack yet" case,
		// so answer with the next step instead of a raw open error.
		if errors.Is(err, os.ErrNotExist) {
			return nil, &NoManifestError{Root: p.root, Err: err}
		}
		return nil, err
	}
	return stack, nil
}

func (p *Platform) StackPrepare(ctx context.Context) (prepared *CompiledStack, err error) {
	defer stackOperation("stack.prepare", "Stack prepare").annotate(&err)
	ctx, release, err := p.beginMutation(ctx, "stack")
	if err != nil {
		return nil, err
	}
	defer release()
	return p.stackPrepare(ctx, nil, true, "", false, false)
}

// stackPrepare materializes stack-owned resources and compiles one complete
// runtime snapshot. A job run with inputs keeps that snapshot in memory: only
// the stable runtime environment is written, so request values never become
// generated runtime state.
func (p *Platform) stackPrepare(ctx context.Context, jobInputs map[string]map[string]string, writeRuntime bool, operationRoot string, chained, transient bool) (*CompiledStack, error) {
	lock := fslock.RootLock(p.root)
	var compiled *CompiledStack
	err := lock.With(ctx, func() error {
		var err error
		compiled, err = p.stackPrepareLocked(ctx, jobInputs, writeRuntime, operationRoot, chained, transient)
		return err
	})
	return compiled, err
}

// stackPrepareLocked requires the root lock. Long-running operations retain
// that lock through execution so receipt recovery cannot mistake them for dead
// owners; ordinary preparation releases it after this shared body returns.
func (p *Platform) stackPrepareLocked(ctx context.Context, jobInputs map[string]map[string]string, writeRuntime bool, operationRoot string, chained, transient bool) (*CompiledStack, error) {
	finishLoading := logctx.Step(ctx, "loading stack")
	stack, err := p.LoadStack()
	finishLoading(err)
	if err != nil {
		return nil, err
	}
	finishSources := logctx.Step(ctx, "materializing sources")
	err = p.materializeStackResources(ctx, stack)
	finishSources(err)
	if err != nil {
		return nil, err
	}
	finishWorkspaces := logctx.Step(ctx, "materializing declared workspaces")
	cut, err := p.materializeDeclaredWorkspaces(ctx, stack)
	finishWorkspaces(err)
	if err != nil {
		return nil, err
	}
	if cut {
		// The cut wrote full workspace records (sources, allocations,
		// resolved chain) to the manifest; reload before compiling.
		if stack, err = p.LoadStack(); err != nil {
			return nil, err
		}
	}
	compileStack := stack
	if operationRoot != "" {
		compileStack, err = jobOperationStack(stack, operationRoot, chained)
		if err != nil {
			return nil, err
		}
	}
	finishCompiling := logctx.Step(ctx, "compiling stack")
	compiledStack, resolvedSecrets, err := p.compileStackArtifactsWithJobInputs(ctx, compileStack, jobInputs, operationRoot != "")
	if err == nil && operationRoot != "" {
		err = contributeOperationIngress(stack, compiledStack)
	}
	finishCompiling(err)
	if err != nil {
		return nil, err
	}
	compiled := compiledStack
	finishWriting := logctx.Step(ctx, "writing runtime files")
	writeErr := p.writeRuntimeEnv(stack, resolvedSecrets)
	if writeErr == nil && writeRuntime {
		writeErr = p.writeCompiled(compiled)
	}
	if writeErr == nil && transient && operationRoot == "" {
		compiled, writeErr = compile(compileStack, p.root, resolvedSecrets, nil, true)
	}
	finishWriting(writeErr)
	return compiled, writeErr
}

func (p *Platform) materializeStackResources(ctx context.Context, stack *manifest.Stack) error {
	// Ensure the stack's declared persist dirs exist before anything runs.
	// Stack-scope subpaths (./data, ./data/pgdata) are relative to the stack
	// root — where the compose file's own ./ binds resolve. Resolving against
	// the root's PARENT silently littered persist dirs one level up for years
	// (and hard-failed once the containerized operator dropped privileges:
	// the parent of the bind mount is a root-owned docker intermediate dir).
	persistRoot := p.root
	_, closePersistPaths, _, err := materializePersistPaths(ctx, targetPathOpener(persistRoot, persistRoot, nil), persistRoot, stack.Persist, nil)
	if err != nil {
		return err
	}
	if err := closePersistPaths(); err != nil {
		return err
	}
	return p.materializeReferencedSources(ctx, stack)
}

// materializeDeclaredWorkspaces cuts every stack-declared workspace whose
// directory does not exist yet — the two-command contract: `angee init`
// renders a manifest that declares the src workspace and `angee dev`
// materializes it. It reports whether any workspace was cut (the manifest
// changed on disk and the caller must reload it).
func (p *Platform) materializeDeclaredWorkspaces(ctx context.Context, stack *manifest.Stack) (bool, error) {
	cut := false
	for _, name := range sortedKeys(stack.Workspaces) {
		workspace := stack.Workspaces[name]
		if workspace.Template == "" {
			continue
		}
		path := filepath.Join(p.root, "workspaces", name)
		if _, err := os.Stat(path); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return cut, err
		}
		finish := logctx.Step(ctx, "materializing workspace "+name)
		ref, err := p.WorkspaceCreate(ctx, api.WorkspaceCreateRequest{
			Template: workspace.Template,
			Name:     name,
			Inputs:   workspace.Inputs,
		})
		finish(err)
		if err != nil {
			return cut, fmt.Errorf("materialize declared workspace %q: %w", name, err)
		}
		for _, warning := range ref.Warnings {
			logctx.From(ctx).Warn(warning)
		}
		cut = true
	}
	return cut, nil
}

func (p *Platform) stageStackResources(ctx context.Context, stack *manifest.Stack, openAbsolute func(string) (*copierx.GuardedPath, error)) (func() error, func() error, func() error, error) {
	persistRoot := p.root
	persistOpener := func(rel string) (*copierx.GuardedPath, error) {
		return openAbsolute(filepath.Join(persistRoot, filepath.FromSlash(rel)))
	}
	rollbackPersist, closePersist, verifyPersist, err := materializePersistPaths(ctx, persistOpener, persistRoot, stack.Persist, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	rollbackSources, closeSources, verifySources, err := p.stageReferencedSources(ctx, stack, openAbsolute)
	if err != nil {
		return nil, nil, nil, errors.Join(err, rollbackPersist())
	}
	rollback := func() error {
		return errors.Join(rollbackSources(), rollbackPersist())
	}
	closeResources := func() error {
		return errors.Join(closeSources(), closePersist())
	}
	verifyResources := func() error {
		return errors.Join(verifySources(), verifyPersist())
	}
	return rollback, closeResources, verifyResources, nil
}

// compileStackArtifacts resolves inputs and compiles runtime documents without
// materializing persist paths or source caches. Secret resolution retains its
// normal backend semantics for imported and generated declarations.
func (p *Platform) compileStackArtifacts(ctx context.Context, stack *manifest.Stack) (*CompiledStack, map[string]string, error) {
	return p.compileStackArtifactsWithJobInputs(ctx, stack, nil, false)
}

func (p *Platform) compileStackArtifactsWithJobInputs(ctx context.Context, stack *manifest.Stack, jobInputs map[string]map[string]string, resolveProcessSecrets bool) (*CompiledStack, map[string]string, error) {
	resolvedSecrets, err := p.resolveRuntimeSecrets(ctx, stack)
	if err != nil {
		return nil, nil, err
	}
	compiled, err := compile(stack, p.root, resolvedSecrets, jobInputs, resolveProcessSecrets)
	if err != nil {
		return nil, nil, err
	}
	return compiled, resolvedSecrets, nil
}

// resolveRuntimeSecrets resolves the secrets the stack's runtime is made
// with: what its services and jobs may refer to, and what the runtimes are
// given. That is every declared secret but the SSH keys of its sources
// (sourceKeySecrets), which are the operator's alone: it reads one when it
// reaches the source's remote (ensureSourceKey), and that is where a key
// that is not set is reported. A key is therefore not resolved here, not
// even to require it, never written to run/secrets.env, and a service that
// refers to one fails to compile.
func (p *Platform) resolveRuntimeSecrets(ctx context.Context, stack *manifest.Stack) (map[string]string, error) {
	backend, err := secrets.FromManifest(p.root, stack.SecretsBackend, substitute.SecretEnvName)
	if err != nil {
		return nil, err
	}
	declarations := stack.Secrets
	if keys := sourceKeySecrets(stack); len(keys) > 0 {
		declarations = make(map[string]manifest.Secret, len(stack.Secrets))
		for name, spec := range stack.Secrets {
			if !keys[name] {
				declarations[name] = spec
			}
		}
	}
	return secrets.ResolveDeclarations(ctx, backend, declarations, os.LookupEnv)
}

// runtimeEnvFile is the env file the runtime backends export to what they
// run (docker compose, process-compose and its processes): run/secrets.env
// under OpenBao, else the env-file backend's own file. That file is where
// the backend keeps every secret, the SSH keys of the stack's sources
// included, so a stack that has such keys gets a copy of it without them
// (runtimeEnvCopy), written again whenever the file has changed.
//
// process-compose also loads `.env` from the directory it runs in, the stack
// root, on its own. The process-compose backend switches that off for any
// env file under run/ (proccompose.childEnv), and the copy says so itself
// (PC_DISABLE_DOTENV): its processes then get the copy's entries, which are
// the file's but for the keys, from the supervisor's environment alone, and
// a copy that could not be written leaves them without those entries.
func (p *Platform) runtimeEnvFile(stack *manifest.Stack) string {
	if stack.SecretsBackend.Type == "openbao" {
		return filepath.Join(p.root, "run", "secrets.env")
	}
	stored := stack.EnvFilePath(p.root)
	keys := sourceKeySecrets(stack)
	if len(keys) == 0 {
		return stored
	}
	withheld := make(map[string]bool, len(keys))
	for name := range keys {
		withheld[substitute.SecretEnvName(name)] = true
	}
	return writeRuntimeEnvCopy(stored, p.runtimeEnvCopy(stack), withheld, p.activeEnvFileUsesPath(stack, filepath.Join(p.root, ".env")))
}

// runtimeEnvCopy is where the copy of the env file that the runtimes read
// in place of it is kept: run/runtime.env, or run/runtime.services.env for
// a stack whose env file is that very file.
func (p *Platform) runtimeEnvCopy(stack *manifest.Stack) string {
	copyPath := filepath.Join(p.root, "run", "runtime.env")
	if p.activeEnvFileUsesPath(stack, copyPath) {
		copyPath = filepath.Join(p.root, "run", "runtime.services.env")
	}
	return copyPath
}

// processComposeNoDotenv is the entry that keeps process-compose from loading
// `.env` from its working directory itself.
const processComposeNoDotenv = "PC_DISABLE_DOTENV"

// runtimeEnvCopyHeader is the first line of the copy: it says what the file
// is, and is how a bring-up knows a copy it may remove.
const runtimeEnvCopyHeader = "# Written by angee: the stack's env file without the SSH keys of its sources, for the runtimes. Do not edit.\n"

// writeRuntimeEnvCopy makes copyPath hold the env file stored without the
// entries whose names are withheld, under runtimeEnvCopyHeader, and returns
// the file the runtimes are to read: the copy, or stored itself when it does
// not exist and so has nothing to withhold. With noDotenv the copy also sets
// processComposeNoDotenv, unless stored says otherwise. Should the copy not
// be writable, its path is returned all the same, with a warning: the
// runtimes then fail on a missing file, or read an older copy, but are never
// handed what is withheld.
func writeRuntimeEnvCopy(stored, copyPath string, withheld map[string]bool, noDotenv bool) string {
	data, err := os.ReadFile(stored)
	if errors.Is(err, fs.ErrNotExist) {
		return stored
	}
	if err == nil {
		var out strings.Builder
		out.WriteString(runtimeEnvCopyHeader)
		for line := range strings.Lines(string(data)) {
			name, _, ok := strings.Cut(line, "=")
			name = strings.TrimSpace(name)
			if ok && withheld[name] {
				continue
			}
			if ok && name == processComposeNoDotenv {
				noDotenv = false
			}
			out.WriteString(line)
		}
		if noDotenv {
			if !strings.HasSuffix(out.String(), "\n") {
				out.WriteByte('\n')
			}
			out.WriteString(processComposeNoDotenv + "=1\n")
		}
		if err = os.MkdirAll(filepath.Dir(copyPath), 0o755); err == nil {
			err = writePrivateFile(copyPath, out.String())
		}
	}
	if err != nil {
		logctx.From(context.Background()).Warn(fmt.Sprintf("could not write %s, the env file the runtimes read without the SSH keys of the stack's sources: %v", copyPath, err))
	}
	return copyPath
}

func (p *Platform) writeRuntimeEnv(stack *manifest.Stack, resolved map[string]string) error {
	if stack.SecretsBackend.Type == "openbao" || len(sourceKeySecrets(stack)) == 0 {
		// No copy of the env file is read any more (runtimeEnvFile): one an
		// earlier manifest left holds secrets, and goes.
		copyPath := p.runtimeEnvCopy(stack)
		if data, err := os.ReadFile(copyPath); err == nil && strings.HasPrefix(string(data), runtimeEnvCopyHeader) {
			if err := os.Remove(copyPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	openBaoPath := filepath.Join(p.root, "run", "secrets.env")
	if stack.SecretsBackend.Type != "openbao" || len(resolved) == 0 {
		return p.removeObsoleteOpenBaoRuntimeEnv(stack, openBaoPath)
	}
	path := openBaoPath
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, runtimeSecretsEnv(resolved), 0o600)
}

// runtimeSecretsEnv is the content of run/secrets.env, the env file the
// runtimes read a stack's resolved OpenBao secrets from: one KEY=value line
// per secret, sorted by name. A value that holds a line break, as a private
// key does, is written quoted, as the env-file backend writes its values, so
// it stays one entry; any other is written as it is.
func runtimeSecretsEnv(resolved map[string]string) []byte {
	var out strings.Builder
	for _, key := range sortedKeys(resolved) {
		value := resolved[key]
		if strings.ContainsAny(value, "\n\r") {
			value = strconv.Quote(value)
		}
		out.WriteString(substitute.SecretEnvName(key))
		out.WriteByte('=')
		out.WriteString(value)
		out.WriteByte('\n')
	}
	return []byte(out.String())
}

func (p *Platform) retainActiveEnvFile(stack *manifest.Stack, openAbsolute func(string) (*copierx.GuardedPath, error)) (func() error, func() error, error) {
	if stack.SecretsBackend.Type == "openbao" {
		noop := func() error { return nil }
		return noop, noop, nil
	}
	configured := stack.EnvFilePath(p.root)
	entry, err := openAbsolute(configured)
	if err != nil {
		return nil, nil, err
	}
	info, exists, err := entry.Lstat()
	if err != nil {
		_ = entry.Close()
		return nil, nil, err
	}
	guards := []*copierx.GuardedPath{entry}
	var target *copierx.GuardedPath
	resolvedTarget := ""
	if exists {
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(configured)
			if err != nil {
				_ = entry.Close()
				return nil, nil, err
			}
			resolvedTarget = resolved
			target, err = openAbsolute(resolved)
			if err != nil {
				_ = entry.Close()
				return nil, nil, err
			}
			guards = append(guards, target)
		}
	}
	verify := func() error {
		var result error
		if exists {
			result = errors.Join(result, entry.VerifyPathEntryIdentity(configured))
		} else {
			result = errors.Join(result, entry.VerifyPathAbsent(configured))
		}
		if target != nil {
			result = errors.Join(result, target.VerifyPathEntryIdentity(resolvedTarget))
		}
		return result
	}
	closeGuards := func() error {
		var result error
		for _, guard := range guards {
			result = errors.Join(result, guard.Close())
		}
		return result
	}
	return verify, closeGuards, nil
}

func (p *Platform) activeEnvFileUsesPath(stack *manifest.Stack, candidate string) bool {
	if stack.SecretsBackend.Type == "openbao" {
		return false
	}
	configured := stack.EnvFilePath(p.root)
	if filepath.Clean(configured) == filepath.Clean(candidate) {
		return true
	}
	configuredInfo, configuredErr := os.Stat(configured)
	candidateInfo, candidateErr := os.Stat(candidate)
	return configuredErr == nil && candidateErr == nil && os.SameFile(configuredInfo, candidateInfo)
}

func (p *Platform) removeObsoleteOpenBaoRuntimeEnv(stack *manifest.Stack, candidate string) error {
	if p.activeEnvFileUsesPath(stack, candidate) {
		return nil
	}
	verifyEnv, closeEnv, err := p.retainActiveEnvFile(stack, openAbsoluteGuardedPath)
	if err != nil {
		return err
	}
	defer func() { _ = closeEnv() }()
	if p.activeEnvFileUsesPath(stack, candidate) {
		return nil
	}
	destination, err := openAbsoluteGuardedPath(candidate)
	if err != nil {
		return err
	}
	defer func() { _ = destination.Close() }()
	data, info, exists, err := destination.ReadRegularFile()
	if err != nil {
		return err
	}
	if !exists {
		return errors.Join(verifyEnv(), destination.VerifyPathAbsent(candidate))
	}
	if err := destination.RemoveAll(); err != nil {
		return err
	}
	postErr := errors.Join(verifyEnv(), destination.VerifyPathAbsent(candidate))
	if postErr != nil {
		return joinRollbackErrors(postErr, func() error { return destination.WriteFile(data, info.Mode().Perm()) })
	}
	return nil
}

func (p *Platform) runtimeArtifactDocuments(renderTarget string, stack *manifest.Stack, compiled *CompiledStack, resolved map[string]string) (map[string][]byte, map[string]bool, map[string]fs.FileMode, error) {
	documents := map[string][]byte{}
	deletions := map[string]bool{}
	modes := map[string]fs.FileMode{}
	relative := func(path string) (string, error) {
		rel, err := filepath.Rel(renderTarget, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("runtime artifact %q escapes render target %q", path, renderTarget)
		}
		return filepath.ToSlash(rel), nil
	}
	add := func(path string, data []byte, mode fs.FileMode) error {
		rel, err := relative(path)
		if err != nil {
			return err
		}
		documents[rel] = data
		modes[rel] = mode
		return nil
	}
	remove := func(path string) error {
		rel, err := relative(path)
		if err != nil {
			return err
		}
		deletions[rel] = true
		return nil
	}
	openBaoPath := filepath.Join(p.root, "run", "secrets.env")
	if stack.SecretsBackend.Type == "openbao" && len(resolved) != 0 {
		if err := add(openBaoPath, runtimeSecretsEnv(resolved), 0o600); err != nil {
			return nil, nil, nil, err
		}
	} else if !p.activeEnvFileUsesPath(stack, openBaoPath) {
		if err := remove(openBaoPath); err != nil {
			return nil, nil, nil, err
		}
	}
	composePath := filepath.Join(p.root, "docker-compose.yaml")
	if len(compiled.Compose.Services) > 0 {
		data, err := compose.Marshal(compiled.Compose)
		if err != nil {
			return nil, nil, nil, err
		}
		if err := add(composePath, data, 0o644); err != nil {
			return nil, nil, nil, err
		}
	} else if err := remove(composePath); err != nil {
		return nil, nil, nil, err
	}
	processPath := filepath.Join(p.root, "process-compose.yaml")
	if len(compiled.ProcessCompose.Processes) > 0 {
		data, err := proccompose.Marshal(compiled.ProcessCompose)
		if err != nil {
			return nil, nil, nil, err
		}
		if err := add(processPath, data, 0o644); err != nil {
			return nil, nil, nil, err
		}
	} else if err := remove(processPath); err != nil {
		return nil, nil, nil, err
	}
	return documents, deletions, modes, nil
}

func (p *Platform) StackCompile(ctx context.Context) (*CompiledStack, error) {
	ctx, release, err := p.beginMutation(ctx, "stack")
	if err != nil {
		return nil, err
	}
	defer release()
	stack, err := p.LoadStack()
	if err != nil {
		return nil, err
	}
	resolvedSecrets, err := p.resolveRuntimeSecrets(ctx, stack)
	if err != nil {
		return nil, err
	}
	if err := p.materializeReferencedSources(ctx, stack); err != nil {
		return nil, err
	}
	return Compile(stack, p.root, resolvedSecrets)
}

func (p *Platform) StackStatus(ctx context.Context) (api.StackStatusResponse, error) {
	if err := ctx.Err(); err != nil {
		return api.StackStatusResponse{}, err
	}
	stack, err := p.LoadStack()
	if err != nil {
		return api.StackStatusResponse{}, err
	}
	resp := api.StackStatusResponse{
		Root:       p.root,
		Name:       stack.Name,
		Services:   map[string]api.ServiceState{},
		Jobs:       map[string]api.JobState{},
		Workspaces: map[string]api.WorkspaceRef{},
	}
	runtimeStates := p.runtimeServiceStates(ctx, stack)
	attempts, err := p.latestJobAttempts(ctx)
	if err != nil {
		return api.StackStatusResponse{}, err
	}
	for name, attempt := range attempts {
		if job, exists := stack.Jobs[name]; exists && attempt.owns(runtimeStates[name]) {
			runtimeStates[name] = attempt.runtimeState(name, string(job.Runtime))
		}
	}
	outcomes := stackOutcomes(stack, runtimeStates)
	for _, name := range sortedKeys(stack.Services) {
		service := stack.Services[name]
		observed := runtimeStates[name]
		status := observed.State
		if status == "" {
			status = "declared"
		}
		state := api.ServiceState{Name: name, Runtime: string(service.Runtime), Status: status, Outcome: outcomes[name], ExitCode: runtimeExitCode(observed), Restarts: observed.Restarts, Health: observed.Health}
		switch state.Outcome {
		case api.JobSkipped:
			state.Reason = skipReason(stack, runtimeStates, outcomes, name)
		case api.JobPending:
			state.Reason = waitReason(stack, runtimeStates, outcomes, name)
		case api.JobFailed:
			if startFailed(observed) {
				state.Reason = couldNotStart
			}
		}
		resp.Services[name] = state
		countOutcome(&resp.Summary.Services, outcomes[name])
	}
	for _, name := range sortedKeys(stack.Jobs) {
		job := stack.Jobs[name]
		observed := runtimeStates[name]
		state := api.JobState{Name: name, Runtime: string(job.Runtime), Status: outcomes[name], ExitCode: runtimeExitCode(observed)}
		switch state.Status {
		case api.JobSkipped:
			state.Reason = skipReason(stack, runtimeStates, outcomes, name)
		case api.JobPending:
			state.Reason = waitReason(stack, runtimeStates, outcomes, name)
		case api.JobFailed:
			if startFailed(observed) {
				state.Reason = couldNotStart
			}
		}
		if attempt, exists := attempts[name]; exists && attempt.owns(observed) && attempt.node.Message != "" {
			state.Reason = attempt.node.Message
		}
		resp.Jobs[name] = state
		countOutcome(&resp.Summary.Jobs, outcomes[name])
	}
	for _, name := range sortedKeys(stack.Workspaces) {
		workspace := stack.Workspaces[name]
		resp.Workspaces[name] = api.WorkspaceRef{
			Name:         name,
			Path:         filepath.Join(p.root, "workspaces", name),
			Template:     workspace.Template,
			TTL:          workspace.TTL,
			TTLExpiresAt: workspace.TTLExpiresAt,
		}
	}
	return resp, nil
}

// runtimeServiceStates returns the observed runtime state of each service and
// job keyed by manifest name, merged across the container and local backends.
// Stopped containers are included so a finished container job and a crashed
// container service report their exit. A missing process-compose supervisor is
// the normal stopped-stack state and remains silent, as does a query that
// failed because ctx ended (Ctrl-C reaches the query too); other query
// failures are warned and represented as unknown.
func (p *Platform) runtimeServiceStates(ctx context.Context, stack *manifest.Stack) map[string]runtime.ServiceStatus {
	states := map[string]runtime.ServiceStatus{}
	if statusArtifactExists(filepath.Join(p.root, "docker-compose.yaml")) {
		if statuses, err := p.composeBackend.Status(ctx, runtime.StatusRequest{Root: p.root, EnvFile: p.runtimeEnvFile(stack), All: true}); err == nil {
			for _, s := range statuses {
				states[s.Name] = s
			}
		} else if ctx.Err() == nil {
			logctx.From(ctx).Warn("could not query docker compose status: " + err.Error())
			markRuntimeUnknown(states, stack, manifest.RuntimeContainer)
		}
	}
	if statusArtifactExists(filepath.Join(p.root, "process-compose.yaml")) {
		procReq := runtime.StatusRequest{Root: p.root, EnvFile: p.runtimeEnvFile(stack), ControlPort: processComposeControlPort(stack)}
		if statuses, err := p.procBackend.Status(ctx, procReq); err == nil {
			for _, s := range statuses {
				states[s.Name] = s
			}
		} else if !processComposeNotRunning(err) && ctx.Err() == nil {
			logctx.From(ctx).Warn("could not query process-compose status: " + err.Error())
			markRuntimeUnknown(states, stack, manifest.RuntimeLocal)
		}
	}
	return states
}

func statusArtifactExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

func processComposeNotRunning(err error) bool {
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "connection refused") || strings.Contains(message, "no listener")
}

func markRuntimeUnknown(states map[string]runtime.ServiceStatus, stack *manifest.Stack, target manifest.Runtime) {
	for name, service := range stack.Services {
		if service.Runtime == target {
			states[name] = runtime.ServiceStatus{Name: name, Runtime: string(target), State: "unknown"}
		}
	}
	for name, job := range stack.Jobs {
		if job.Runtime == target {
			states[name] = runtime.ServiceStatus{Name: name, Runtime: string(target), State: "unknown"}
		}
	}
}

func Compile(stack *manifest.Stack, root string, resolvedSecrets map[string]string) (*CompiledStack, error) {
	return compile(stack, root, resolvedSecrets, nil, false)
}

// compile renders the stack's runtime documents.
func compile(stack *manifest.Stack, root string, resolvedSecrets map[string]string, jobInputs map[string]map[string]string, resolveProcessSecrets bool) (*CompiledStack, error) {
	secretEnvVars := map[string]string{}
	for name := range resolvedSecrets {
		secretEnvVars[name] = substitute.SecretEnvName(name)
	}
	ctx := baseSubstitutionContext(stack, root, resolvedSecrets, secretEnvVars)
	mountResolver := resourceResolver(stack, root)

	compiled := &CompiledStack{
		Compose: compose.File{
			// Project identity is derived from the absolute root, not stack.Name:
			// the Compose project is a daemon-global namespace and stack.Name is a
			// non-unique display label. See composeProjectName.
			Name:     composeProjectName(stack.Name, root),
			Services: map[string]compose.Service{},
			Volumes:  map[string]compose.Volume{},
		},
		ProcessCompose: proccompose.File{
			Version:   "0.5",
			Processes: map[string]proccompose.Process{},
		},
		SecretEnvVars: secretEnvVars,
	}

	for name, volume := range stack.Volumes {
		compiled.Compose.Volumes[name] = compose.Volume{Driver: composeVolumeDriver(volume.Driver)}
	}

	for _, name := range sortedKeys(stack.Services) {
		service := stack.Services[name]
		svcCtx := ctx
		if resolveProcessSecrets && service.Runtime == manifest.RuntimeLocal {
			svcCtx.SecretEnvVars = nil
		}
		svcCtx.Name = name
		env, err := substitute.ResolveMap(service.Env, svcCtx)
		if err != nil {
			return nil, fmt.Errorf("service %s env: %w", name, err)
		}
		command, err := substitute.ResolveSlice(service.Command, svcCtx)
		if err != nil {
			return nil, fmt.Errorf("service %s command: %w", name, err)
		}
		ports, err := substitute.ResolveSlice([]string(service.Ports), svcCtx)
		if err != nil {
			return nil, fmt.Errorf("service %s ports: %w", name, err)
		}
		mounts, err := substitute.ResolveSlice([]string(service.Mounts), svcCtx)
		if err != nil {
			return nil, fmt.Errorf("service %s mounts: %w", name, err)
		}
		workdir, err := substitute.Resolve(service.Workdir, svcCtx)
		if err != nil {
			return nil, fmt.Errorf("service %s workdir: %w", name, err)
		}
		stopGracePeriod := service.NormalizedStopGracePeriod()
		stopTimeout, err := serviceStopTimeout(stopGracePeriod, service.StopParentOnly)
		if err != nil {
			return nil, fmt.Errorf("service %s stop_grace_period: %w", name, err)
		}
		switch service.Runtime {
		case manifest.RuntimeContainer:
			containerMounts, err := resolveContainerMounts(mounts, mountResolver)
			if err != nil {
				return nil, fmt.Errorf("service %s mounts: %w", name, err)
			}
			compiled.Compose.Services[name] = compose.Service{
				Image:       service.Image,
				Build:       service.Build,
				Command:     command,
				Environment: env,
				Ports:       ports,
				Volumes:     containerMounts,
				// host.docker.internal is Docker Desktop magic; host-gateway gives
				// plain-Linux containers host-local operator access and is harmless on Desktop.
				ExtraHosts:      []string{"host.docker.internal:host-gateway"},
				WorkingDir:      workdir,
				Healthcheck:     composeHealthcheck(service.Ready),
				DependsOn:       composeDependsOn(append(service.After, service.DependsOn...), stack),
				StopGracePeriod: stopGracePeriod,
				Restart:         composeRestart(service.NormalizedRestart()),
			}
		case manifest.RuntimeLocal:
			localEnv, err := localMountEnv(mounts, mountResolver)
			if err != nil {
				return nil, fmt.Errorf("service %s mounts: %w", name, err)
			}
			if len(localEnv) > 0 && env == nil {
				env = map[string]string{}
			}
			for key, value := range localEnv {
				env[key] = value
			}
			workdir, err = mountx.ResolveWorkdir(workdir, mountResolver)
			if err != nil {
				return nil, fmt.Errorf("service %s workdir: %w", name, err)
			}
			if workdir != "" && !filepath.IsAbs(workdir) {
				workdir = filepath.Join(root, workdir)
			}
			readinessProbe, err := processReadinessProbe(service.Ready, workdir)
			if err != nil {
				return nil, fmt.Errorf("service %s ready: %w", name, err)
			}
			logLocation, logConfig := processLogFile(root, name)
			line := shellCommand(command)
			if service.StopParentOnly {
				// Replace the supervisor's shell so the program owns the tracked PID.
				line = "exec " + line
			}
			compiled.ProcessCompose.Processes[name] = proccompose.Process{
				Command:        line,
				Environment:    envList(env),
				WorkingDir:     workdir,
				ReadinessProbe: readinessProbe,
				DependsOn:      processDependsOn(append(service.After, service.DependsOn...), stack),
				Shutdown:       stopTimeout,
				LogLocation:    logLocation,
				LogConfig:      logConfig,
				Availability:   processAvailability(service.NormalizedRestart()),
			}
		}
	}

	for _, name := range sortedKeys(stack.Jobs) {
		job := stack.Jobs[name]
		jobCtx := ctx
		if resolveProcessSecrets && job.Runtime == manifest.RuntimeLocal {
			jobCtx.SecretEnvVars = nil
		}
		jobCtx.Name = name
		jobCtx.Inputs = jobInputs[name]
		env, err := substitute.ResolveMap(job.Env, jobCtx)
		if err != nil {
			return nil, fmt.Errorf("job %s env: %w", name, err)
		}
		command, err := substitute.ResolveSlice(job.Command, jobCtx)
		if err != nil {
			return nil, fmt.Errorf("job %s command: %w", name, err)
		}
		mounts, err := substitute.ResolveSlice([]string(job.Mounts), jobCtx)
		if err != nil {
			return nil, fmt.Errorf("job %s mounts: %w", name, err)
		}
		workdir, err := substitute.Resolve(job.Workdir, jobCtx)
		if err != nil {
			return nil, fmt.Errorf("job %s workdir: %w", name, err)
		}
		if job.Runtime == manifest.RuntimeContainer {
			containerMounts, err := resolveContainerMounts(mounts, mountResolver)
			if err != nil {
				return nil, fmt.Errorf("job %s mounts: %w", name, err)
			}
			compiled.Compose.Services[name] = compose.Service{Image: job.Image, Build: job.Build, Command: command, Environment: env, Volumes: containerMounts, WorkingDir: workdir, DependsOn: composeDependsOn(job.DependsOn, stack)}
			continue
		}
		localEnv, err := localMountEnv(mounts, mountResolver)
		if err != nil {
			return nil, fmt.Errorf("job %s mounts: %w", name, err)
		}
		if len(localEnv) > 0 && env == nil {
			env = map[string]string{}
		}
		for key, value := range localEnv {
			env[key] = value
		}
		workdir, err = mountx.ResolveWorkdir(workdir, mountResolver)
		if err != nil {
			return nil, fmt.Errorf("job %s workdir: %w", name, err)
		}
		if workdir != "" && !filepath.IsAbs(workdir) {
			workdir = filepath.Join(root, workdir)
		}
		shutdown, err := serviceStopTimeout(manifest.DefaultStopGracePeriod, false)
		if err != nil {
			return nil, fmt.Errorf("job %s default stop grace: %w", name, err)
		}
		logLocation, logConfig := processLogFile(root, name)
		compiled.ProcessCompose.Processes[name] = proccompose.Process{
			Command:     shellCommand(command),
			Environment: envList(env),
			WorkingDir:  workdir,
			DependsOn:   processDependsOn(job.DependsOn, stack),
			// Local jobs share the runtime's default bounded shutdown so the
			// foreground supervisor can honor every process before its own exit.
			Shutdown:    shutdown,
			LogLocation: logLocation,
			LogConfig:   logConfig,
		}
	}

	edgeBackend, err := edge.FromManifest(stack.Ingress)
	if err != nil {
		return nil, fmt.Errorf("ingress backend: %w", err)
	}
	if err := edgeBackend.Contribute(stack, &compiled.Compose); err != nil {
		return nil, fmt.Errorf("ingress contribute: %w", err)
	}

	return compiled, nil
}

// processLogFile returns the file process-compose keeps a local service's or
// job's output in, run/logs/<name>.log, and its log configuration. The
// supervisor's in-memory buffer holds only the last 1000 lines and ends with
// it; the file keeps the rest as plain text lines, each with its time and
// level, flushed line by line and rotated by process-compose at 10 MB with
// three rotated files kept (40 MB at most per process). A name with a path
// separator gets no file.
func processLogFile(root, name string) (string, *proccompose.LogConfig) {
	if strings.ContainsRune(name, '/') || strings.ContainsRune(name, filepath.Separator) {
		return "", nil
	}
	return filepath.Join(root, "run", "logs", name+".log"), &proccompose.LogConfig{
		FlushEachLine:   true,
		DisableJSON:     true,
		NoColor:         true,
		NoMetadata:      true,
		AddTimestamp:    true,
		TimestampFormat: "2006-01-02T15:04:05.000Z07:00",
		Rotation:        &proccompose.LogRotation{MaxSizeMB: 10, MaxBackups: 3},
	}
}

func envList(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := sortedKeys(env)
	items := make([]string, 0, len(keys))
	for _, key := range keys {
		items = append(items, key+"="+env[key])
	}
	return items
}

func processDependsOn(names []string, stack *manifest.Stack) map[string]proccompose.ProcessDependency {
	if len(names) == 0 {
		return nil
	}
	deps := map[string]proccompose.ProcessDependency{}
	for _, name := range names {
		condition := "process_started"
		if _, ok := stack.Jobs[name]; ok {
			condition = "process_completed_successfully"
		} else if service, ok := stack.Services[name]; ok && service.Ready != nil {
			condition = "process_healthy"
		}
		deps[name] = proccompose.ProcessDependency{Condition: condition}
	}
	return deps
}

// processAvailability compiles a service's restart policy for process-compose.
//
// It sets no backoff, so process-compose's own one second applies. Its backoff
// is constant, and `process restart` also waits it out between stopping and
// starting the process, so a longer one would add to every restart's downtime,
// once per service in a chained restart. A crash loop's output stays bounded by
// the rotated log file each local service writes.
//
// It sets no restart limit: process-compose counts every restart since the
// process was last started and never resets the count after a healthy run, so
// any limit would leave a long-running service down after enough crashes,
// however far apart.
func processAvailability(policy manifest.RestartPolicy) *proccompose.Availability {
	return &proccompose.Availability{Restart: string(policy)}
}

// composeRestart compiles a service's restart policy for Docker Compose.
// Docker never restarts a container it was asked to stop; unless-stopped also
// keeps such a container stopped when the Docker daemon restarts.
func composeRestart(policy manifest.RestartPolicy) string {
	switch policy {
	case manifest.RestartNo:
		return "no"
	case manifest.RestartAlways:
		return "unless-stopped"
	default:
		return "on-failure"
	}
}

func composeDependsOn(names []string, stack *manifest.Stack) map[string]compose.ServiceDependency {
	if len(names) == 0 {
		return nil
	}
	deps := map[string]compose.ServiceDependency{}
	for _, name := range names {
		condition := "service_started"
		if _, ok := stack.Jobs[name]; ok {
			condition = "service_completed_successfully"
		} else if service, ok := stack.Services[name]; ok && service.Ready != nil {
			condition = "service_healthy"
		}
		deps[name] = compose.ServiceDependency{Condition: condition}
	}
	return deps
}

func composeHealthcheck(probe *manifest.ReadyProbe) *compose.Healthcheck {
	if probe == nil {
		return nil
	}
	normalized := probe.Normalized()
	healthcheck := &compose.Healthcheck{
		Interval:    normalized.Interval,
		Timeout:     normalized.Timeout,
		Retries:     *normalized.Retries,
		StartPeriod: normalized.StartPeriod,
	}
	switch {
	case normalized.HTTP != nil:
		url := fmt.Sprintf("http://127.0.0.1:%d%s", normalized.HTTP.Port, normalized.HTTP.Path)
		quotedURL := escapeRuntimeInterpolation(shellQuote(url))
		healthcheck.Test = []string{
			"CMD-SHELL",
			"wget -qO- " + quotedURL + " >/dev/null 2>&1 || curl -fsS " + quotedURL + " >/dev/null",
		}
	case normalized.TCP != nil:
		healthcheck.Test = []string{"CMD-SHELL", fmt.Sprintf("nc -z 127.0.0.1 %d", normalized.TCP.Port)}
	case normalized.Cmd != nil:
		healthcheck.Test = make([]string, 1, len(normalized.Cmd)+1)
		healthcheck.Test[0] = "CMD"
		for _, arg := range normalized.Cmd {
			healthcheck.Test = append(healthcheck.Test, escapeRuntimeInterpolation(arg))
		}
	case normalized.File != "":
		healthcheck.Test = []string{"CMD-SHELL", "test -s " + escapeRuntimeInterpolation(shellQuote(normalized.File))}
	}
	return healthcheck
}

// processReadinessProbe renders a manifest readiness probe for process-compose.
// workdir is the resolved service working directory; exec probes run there so
// relative file and cmd probes resolve like the service command does.
func processReadinessProbe(probe *manifest.ReadyProbe, workdir string) (*proccompose.Probe, error) {
	if probe == nil {
		return nil, nil
	}
	normalized := probe.Normalized()
	initialDelay, err := durationSecondsCeil(normalized.StartPeriod)
	if err != nil {
		return nil, fmt.Errorf("start_period: %w", err)
	}
	period, err := durationSecondsCeil(normalized.Interval)
	if err != nil {
		return nil, fmt.Errorf("interval: %w", err)
	}
	timeout, err := durationSecondsCeil(normalized.Timeout)
	if err != nil {
		return nil, fmt.Errorf("timeout: %w", err)
	}
	readinessProbe := &proccompose.Probe{
		InitialDelaySeconds: initialDelay,
		PeriodSeconds:       period,
		TimeoutSeconds:      timeout,
		FailureThreshold:    *normalized.Retries,
	}
	switch {
	case normalized.HTTP != nil:
		readinessProbe.HTTPGet = &proccompose.HTTPGet{
			Host:   "127.0.0.1",
			Port:   strconv.Itoa(normalized.HTTP.Port),
			Path:   escapeRuntimeInterpolation(normalized.HTTP.Path),
			Scheme: "http",
		}
	case normalized.TCP != nil:
		readinessProbe.Exec = &proccompose.ExecProbe{Command: fmt.Sprintf("nc -z 127.0.0.1 %d", normalized.TCP.Port)}
	case normalized.Cmd != nil:
		readinessProbe.Exec = &proccompose.ExecProbe{Command: escapeRuntimeInterpolation(shellCommand(normalized.Cmd))}
	case normalized.File != "":
		readinessProbe.Exec = &proccompose.ExecProbe{Command: "test -s " + escapeRuntimeInterpolation(shellQuote(normalized.File))}
	}
	if readinessProbe.Exec != nil && workdir != "" {
		readinessProbe.Exec.WorkingDir = workdir
	}
	return readinessProbe, nil
}

func durationSecondsCeil(value string) (int, error) {
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, err
	}
	seconds := duration / time.Second
	if duration > 0 && duration%time.Second != 0 {
		seconds++
	}
	return int(seconds), nil
}

func serviceStopTimeout(value string, parentOnly bool) (*proccompose.Shutdown, error) {
	if value == "" {
		return nil, nil
	}
	seconds, err := durationSecondsCeil(value)
	if err != nil {
		return nil, err
	}
	if seconds < 1 {
		return nil, fmt.Errorf("must be a positive duration")
	}
	// process-compose's file loader normally supplies SIGTERM (15), but its
	// named-update API accepts an already-decoded process and does not run that
	// defaulting pass. Carry the native default in the transient update too.
	return &proccompose.Shutdown{TimeoutSeconds: seconds, Signal: 15, ParentOnly: parentOnly}, nil
}

func escapeRuntimeInterpolation(value string) string {
	return strings.ReplaceAll(value, "$", "$$")
}

// resolveContainerMounts renders a container's mounts as compose volumes. A
// read-only bind:// mount uses the long syntax that refuses a missing host
// path, which Docker would otherwise create as an empty root-owned directory.
func resolveContainerMounts(mounts []string, resolver mountx.Resolver) ([]compose.ServiceVolume, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	resolved := make([]compose.ServiceVolume, 0, len(mounts))
	for _, raw := range mounts {
		if !strings.Contains(raw, "://") {
			resolved = append(resolved, compose.ShortVolume(raw))
			continue
		}
		if m, err := mountx.Parse(raw); err == nil && m.Scheme == "bind" && m.ReadOnly {
			resolved = append(resolved, compose.ServiceVolume{Bind: &compose.ReadOnlyBind{Source: m.BindSource(), Target: m.Target}})
			continue
		}
		mount, err := mountx.ResolveContainer(raw, resolver)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, compose.ShortVolume(mount))
	}
	return resolved, nil
}

func localMountEnv(mounts []string, resolver mountx.Resolver) (map[string]string, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	env := map[string]string{}
	for _, raw := range mounts {
		if !strings.Contains(raw, "://") {
			continue
		}
		key, value, err := mountx.ResolveLocalEnv(raw, resolver)
		if err != nil {
			return nil, err
		}
		env[key] = value
	}
	return env, nil
}

func resourceResolver(stack *manifest.Stack, root string) mountx.Resolver {
	resolver := mountx.Resolver{
		Workspaces: map[string]string{},
		Sources:    map[string]string{},
		Volumes:    map[string]string{},
	}
	for name := range stack.Workspaces {
		resolver.Workspaces[name] = filepath.Join(root, "workspaces", name)
	}
	for name, source := range stack.Sources {
		if source.Kind == "local" && source.Path != "" {
			resolver.Sources[name] = manifest.ResolvePath(root, source.Path)
			continue
		}
		cachePath := source.CachePath
		if cachePath == "" {
			cachePath = filepath.Join("sources", name)
		}
		resolver.Sources[name] = manifest.ResolvePath(root, cachePath)
	}
	for name, volume := range stack.Volumes {
		path := volume.Path
		if path == "" {
			path = filepath.Join("volumes", name)
		}
		resolver.Volumes[name] = manifest.ResolvePath(root, path)
	}
	return resolver
}

func shellCommand(args []string) string {
	if len(args) == 0 {
		return ""
	}
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = shellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

func shellQuote(arg string) string {
	if arg == "" {
		return "''"
	}
	if strings.IndexFunc(arg, func(r rune) bool { return !isShellSafeRune(r) }) == -1 {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
}

func isShellSafeRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_+-=./:", r)
}

func (p *Platform) writeCompiled(compiled *CompiledStack) error {
	composePath := filepath.Join(p.root, "docker-compose.yaml")
	if len(compiled.Compose.Services) > 0 {
		data, err := compose.Marshal(compiled.Compose)
		if err != nil {
			return err
		}
		if err := os.WriteFile(composePath, data, 0o644); err != nil {
			return err
		}
	} else if err := os.Remove(composePath); err != nil && !os.IsNotExist(err) {
		return err
	}
	processPath := filepath.Join(p.root, "process-compose.yaml")
	if len(compiled.ProcessCompose.Processes) > 0 {
		data, err := proccompose.Marshal(compiled.ProcessCompose)
		if err != nil {
			return err
		}
		if err := os.WriteFile(processPath, data, 0o644); err != nil {
			return err
		}
	} else if err := os.Remove(processPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (c *CompiledStack) Text() (string, error) {
	var out strings.Builder
	if len(c.Compose.Services) > 0 {
		data, err := compose.Marshal(c.Compose)
		if err != nil {
			return "", err
		}
		out.WriteString("# docker-compose.yaml\n")
		out.Write(data)
		if !strings.HasSuffix(out.String(), "\n") {
			out.WriteByte('\n')
		}
	}
	if len(c.ProcessCompose.Processes) > 0 {
		data, err := proccompose.Marshal(c.ProcessCompose)
		if err != nil {
			return "", err
		}
		if out.Len() > 0 {
			out.WriteString("---\n")
		}
		out.WriteString("# process-compose.yaml\n")
		out.Write(data)
	}
	if out.Len() == 0 {
		out.WriteString("# no runtime services declared\n")
	}
	return out.String(), nil
}

func baseSubstitutionContext(stack *manifest.Stack, root string, resolvedSecrets, secretEnvVars map[string]string) substitute.Context {
	ports := make(map[string]int, len(stack.Ports))
	for name, port := range stack.Ports {
		ports[name] = port.Value
	}
	workspaces := make(map[string]string, len(stack.Workspaces))
	for name := range stack.Workspaces {
		workspaces[name] = filepath.Join(root, "workspaces", name)
	}
	sources := make(map[string]string, len(stack.Sources))
	for name, source := range stack.Sources {
		cachePath := source.CachePath
		if cachePath == "" {
			cachePath = filepath.Join("sources", name)
		}
		sources[name] = manifest.ResolvePath(root, cachePath)
	}
	return substitute.Context{
		Secrets:       resolvedSecrets,
		SecretEnvVars: secretEnvVars,
		Ports:         ports,
		Workspaces:    workspaces,
		Sources:       sources,
		Root:          root,
		Operator: substitute.Operator{
			URL:    stack.Operator.URL,
			Domain: stack.Operator.Domain,
		},
	}
}

func composeVolumeDriver(driver string) string {
	if driver == "" || driver == "local-fs" {
		return "local"
	}
	return driver
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func MarshalYAML(v any) ([]byte, error) {
	return yaml.Marshal(v)
}
