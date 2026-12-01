package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ang-ee/angee-operator/api"
	"github.com/ang-ee/angee-operator/internal/cli/inputform"
	"github.com/ang-ee/angee-operator/internal/fslock"
	"github.com/ang-ee/angee-operator/internal/logctx"
	"github.com/ang-ee/angee-operator/internal/operator"
	"github.com/ang-ee/angee-operator/internal/platformclient"
	"github.com/ang-ee/angee-operator/internal/query"
	"github.com/ang-ee/angee-operator/internal/service"
	"github.com/ang-ee/angee-operator/internal/stackroot"
	"github.com/ang-ee/angee-operator/internal/vcs"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
)

// Version is the Angee CLI version printed by the version flag and command.
var Version = "dev"

func Execute() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return NewRootWithIO(os.Stdin, os.Stdout, os.Stderr).ExecuteContext(ctx)
}

func NewRoot(stdout, stderr io.Writer) *cobra.Command {
	return NewRootWithIO(strings.NewReader(""), stdout, stderr)
}

func NewRootWithIO(stdin io.Reader, stdout, stderr io.Writer) *cobra.Command {
	var root string
	var operatorURL string
	var jsonOutput bool
	var verbosity int

	cmd := &cobra.Command{
		Use:           "angee",
		Short:         "Stack manager for angee.ai",
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.SetIn(stdin)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	cmd.PersistentPreRunE = func(runCmd *cobra.Command, _ []string) error {
		count := verbosity
		if !cmd.PersistentFlags().Changed("verbose") {
			if envCount, ok := logctx.CountFromEnv("ANGEE_VERBOSE"); ok {
				count = envCount
			}
		}
		logger := slog.New(logctx.NewCLIHandler(cmd.ErrOrStderr(), logctx.LevelFromCount(count)))
		ctx := logctx.With(runCmd.Context(), logger)
		runCmd.SetContext(fslock.WithCommand(ctx, runCmd.CommandPath()))
		return nil
	}
	cmd.PersistentFlags().StringVar(&root, "root", ".", "ANGEE_ROOT containing angee.yaml")
	cmd.PersistentFlags().StringVar(&operatorURL, "operator", os.Getenv("ANGEE_OPERATOR_URL"), "operator URL for HTTP mode")
	cmd.PersistentFlags().BoolVar(&jsonOutput, "json", false, "write JSON output")
	cmd.PersistentFlags().CountVarP(&verbosity, "verbose", "v", "increase verbosity (-v shows phases, -vv every command and request)")

	cmd.AddCommand(versionCommand(stdout, &jsonOutput))
	cmd.AddCommand(initCommand(stdout, stderr, &root, &operatorURL))
	cmd.AddCommand(stackCommand(stdout, &root, &operatorURL))
	cmd.AddCommand(statusCommand(stdout, &root, &operatorURL, &jsonOutput))
	cmd.AddCommand(runtimeCommands(stdout, &root, &operatorURL)...)
	cmd.AddCommand(serviceCommand(stdout, &root, &operatorURL, &jsonOutput))
	cmd.AddCommand(jobCommand(stdout, &root, &operatorURL, &jsonOutput))
	cmd.AddCommand(sourceCommand(stdout, &root, &operatorURL, &jsonOutput))
	cmd.AddCommand(workspaceCommand(stdout, &root, &operatorURL, &jsonOutput))
	cmd.AddCommand(gitopsCommand(stdout, &root, &operatorURL, &jsonOutput))
	cmd.AddCommand(templateCommand(stdout, &root, &operatorURL, &jsonOutput))
	cmd.AddCommand(tokenCommand(stdout, &root, &operatorURL, &jsonOutput))
	cmd.AddCommand(secretCommand(stdout, stderr, &root, &operatorURL, &jsonOutput))
	cmd.AddCommand(fileCommand(stdout, stderr, &root, &operatorURL, &jsonOutput))
	cmd.AddCommand(doctorCommand(stdout, &root, &jsonOutput))
	cmd.AddCommand(internalCommand(stdout, &root, &operatorURL, &jsonOutput))
	cmd.AddCommand(operatorCommand(stdout, stderr))
	return cmd
}

func versionCommand(stdout io.Writer, jsonOutput *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the Angee CLI version",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if *jsonOutput {
				return writeJSON(stdout, struct {
					Version string `json:"version"`
				}{Version: Version})
			}
			_, err := fmt.Fprintf(stdout, "angee version %s\n", Version)
			return err
		},
	}
}

func initCommand(stdout, stderr io.Writer, root, operatorURL *string) *cobra.Command {
	var template string
	var force bool
	var yes bool
	var inputs []string
	cmd := &cobra.Command{
		Use:   "init [path]",
		Short: "Initialize a stack",
		Long: "Initialize a stack from a template. The default `dev` template renders the\n" +
			"framework-dev stack from the template registry (ang-ee/angee-django, or\n" +
			"ANGEE_TEMPLATE_REGISTRY; fetching it needs git):\n" +
			"a project host at the stack root whose manifest declares the framework\n" +
			"repos as sources — `angee dev` then materializes and boots everything.\n\n" +
			"Review template inputs in a single-screen form before rendering.\n" +
			"Set ANGEE_ACCESSIBLE=1 for line prompts, or use --yes to accept defaults\n" +
			"without a form. Piped stdin and TERM=dumb also use line prompts.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := ""
			if len(args) == 1 {
				path = args[0]
			}
			parsedInputs, err := parseKeyValues(inputs)
			if err != nil {
				return err
			}
			parsedInputs, err = repositoryFlagInputs(cmd, parsedInputs)
			if err != nil {
				return err
			}
			platform, err := initPlatform(cmd.Context(), root, operatorURL, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			parsedInputs, err = resolveStackTemplateInputs(cmd, platform, template, parsedInputs, yes)
			if err != nil {
				return err
			}
			result, err := platform.StackInit(cmd.Context(), template, path, parsedInputs, force)
			if err != nil {
				return stackInitError(template, err)
			}
			_, err = fmt.Fprintf(stdout, "stack template %s initialized as %s\n", result.Template, displayPath(result.Root))
			return err
		},
	}
	cmd.Flags().StringVarP(&template, "template", "t", "dev", "stack template (name, name@ref, <repo>//<path>[@ref] with an owner/repo or git URL, GitHub URL, or absolute path)")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite a non-empty stack root")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "accept template defaults and run non-interactively (no form)")
	cmd.Flags().StringArrayVar(&inputs, "input", nil, "template input K=V")
	cmd.Flags().StringArray("answers", nil, "template answers YAML file (repeatable; later files override earlier ones)")
	addRepositoryFlags(cmd, "")
	return cmd
}

func stackCommand(stdout io.Writer, root, operatorURL *string) *cobra.Command {
	cmd := &cobra.Command{Use: "stack", Short: "Manage stack configuration"}
	var initInputs []string
	var initForce bool
	var initYes bool
	initCmd := &cobra.Command{
		Use:   "init <template> [path]",
		Short: "Initialize a stack from a template",
		Long: "Initialize a stack from a template and review its inputs before rendering.\n\n" +
			"Set ANGEE_ACCESSIBLE=1 for line prompts, or use --yes to accept defaults\n" +
			"without a form. Piped stdin and TERM=dumb also use line prompts.",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := ""
			if len(args) == 2 {
				path = args[1]
			}
			inputs, err := parseKeyValues(initInputs)
			if err != nil {
				return err
			}
			inputs, err = repositoryFlagInputs(cmd, inputs)
			if err != nil {
				return err
			}
			platform, err := initPlatform(cmd.Context(), root, operatorURL, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			inputs, err = resolveStackTemplateInputs(cmd, platform, args[0], inputs, initYes)
			if err != nil {
				return err
			}
			result, err := platform.StackInit(cmd.Context(), args[0], path, inputs, initForce)
			if err != nil {
				return stackInitError(args[0], err)
			}
			_, err = fmt.Fprintf(stdout, "stack template %s initialized as %s\n", result.Template, displayPath(result.Root))
			return err
		},
	}
	initCmd.Flags().BoolVar(&initForce, "force", false, "overwrite a non-empty stack root")
	initCmd.Flags().BoolVarP(&initYes, "yes", "y", false, "accept template defaults and run non-interactively (no form)")
	initCmd.Flags().StringArrayVar(&initInputs, "input", nil, "template input K=V")
	initCmd.Flags().StringArray("answers", nil, "template answers YAML file (repeatable; later files override earlier ones)")
	addRepositoryFlags(initCmd, "")
	cmd.AddCommand(initCmd)
	var updateTemplate, updateDryRun, updateOverwrite, updateInteractive bool
	var updateInputs, updateSkip []string
	updateCmd := &cobra.Command{
		Use:   "update",
		Short: "Update generated runtime files (with --template, re-render angee.yaml from its stack template first)",
		Long: "Regenerate the derived runtime files from angee.yaml.\n\n" +
			"With --template, first re-render angee.yaml from the stack's Copier template: " +
			"template-origin sections are refreshed (template wins for keys it emits; user-added " +
			"keys and operator/workspaces/port_leases/allocated port values are preserved), then " +
			"the runtime files are regenerated. --template runs locally only.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireUpdateInteractiveMode(cmd, updateInteractive); err != nil {
				return err
			}
			if !updateTemplate && (updateInteractive || len(updateInputs) > 0 || cmd.Flags().Changed("answers")) {
				return fmt.Errorf("--interactive, --input, and --answers only apply with --template")
			}
			if !updateTemplate && repositoryFlagsGiven(cmd) {
				return fmt.Errorf("--repository and --extra-source only apply with --template")
			}
			if updateDryRun && !updateTemplate {
				return fmt.Errorf("--dry-run only applies with --template")
			}
			if updateOverwrite && !updateTemplate {
				return fmt.Errorf("--overwrite only applies with --template")
			}
			if len(updateSkip) != 0 && !updateTemplate {
				return fmt.Errorf("--skip only applies with --template")
			}
			if updateTemplate {
				if operatorURL != nil && *operatorURL != "" {
					return fmt.Errorf("--template re-renders the local stack template and is not supported with --operator")
				}
				controlRoot, err := stackroot.Resolve(*root)
				if err != nil {
					return err
				}
				platform, err := newLocalPlatform(controlRoot)
				if err != nil {
					return err
				}
				inputs, err := parseKeyValues(updateInputs)
				if err != nil {
					return err
				}
				inputs, err = repositoryFlagInputs(cmd, inputs)
				if err != nil {
					return err
				}
				inputs, err = resolveUpdateTemplateInputs(cmd, inputs, updateInteractive, "stack", "", platform.StackTemplateInputs)
				if err != nil {
					return err
				}
				res, err := platform.StackUpdateFromTemplate(cmd.Context(), service.StackUpdateTemplateOptions{Inputs: inputs, DryRun: updateDryRun, Overwrite: updateOverwrite, Skip: updateSkip})
				if err != nil {
					return err
				}
				if !res.Changed && len(res.Conflicts) == 0 {
					_, err = fmt.Fprintln(stdout, "stack template up to date")
					return err
				}
				if len(res.Changes) > 0 {
					for _, change := range res.Changes {
						if _, err := fmt.Fprintln(stdout, "  "+change); err != nil {
							return err
						}
					}
				} else if res.Changed {
					if _, err := fmt.Fprintln(stdout, "  (template-origin sections refreshed)"); err != nil {
						return err
					}
				}
				for _, conflict := range res.Conflicts {
					if _, err := fmt.Fprintf(stdout, "  ! files/%s (%s)\n", conflict.Path, conflict.Reason); err != nil {
						return err
					}
				}
				if updateDryRun {
					_, err = fmt.Fprintln(stdout, "dry run: no template output written")
					return err
				}
				_, err = fmt.Fprintln(stdout, "stack updated from template")
				return err
			}
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			if err := platform.StackUpdate(cmd.Context()); err != nil {
				return err
			}
			_, err = fmt.Fprintln(stdout, "stack updated")
			return err
		},
	}
	updateCmd.Flags().BoolVar(&updateTemplate, "template", false, "re-render all stack template output before regenerating runtime files")
	updateCmd.Flags().BoolVar(&updateDryRun, "dry-run", false, "with --template, print changes without writing")
	updateCmd.Flags().BoolVar(&updateOverwrite, "overwrite", false, "with --template, replace conflicting locally modified files")
	updateCmd.Flags().StringArrayVar(&updateSkip, "skip", nil, "with --template, leave matching existing ordinary files untouched (repeatable)")
	updateCmd.Flags().BoolVarP(&updateInteractive, "interactive", "i", false, "with --template, review recorded template inputs before re-rendering")
	updateCmd.Flags().StringArrayVar(&updateInputs, "input", nil, "with --template, override template input K=V")
	updateCmd.Flags().StringArray("answers", nil, "with --template, load template answers YAML (repeatable)")
	addRepositoryFlags(updateCmd, "with --template, replace the recorded list: ")
	cmd.AddCommand(updateCmd)
	var purge bool
	destroyCmd := &cobra.Command{
		Use:   "destroy",
		Short: "Destroy stack runtime resources",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			if err := platform.StackDestroy(cmd.Context(), purge); err != nil {
				return err
			}
			_, err = fmt.Fprintln(stdout, "stack destroyed")
			return err
		},
	}
	destroyCmd.Flags().BoolVar(&purge, "purge", false, "remove runtime state directories")
	cmd.AddCommand(destroyCmd)
	return cmd
}

func runtimeCommands(stdout io.Writer, root, operatorURL *string) []*cobra.Command {
	var build bool
	upCmd := &cobra.Command{
		Use:   "up [service...]",
		Short: "Start container services",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			if err := platform.StackUpForeground(cmd.Context(), args, build, stdout, cmd.ErrOrStderr()); err != nil {
				return err
			}
			_, err = fmt.Fprintln(stdout, "container services started")
			return err
		},
	}
	upCmd.Flags().BoolVar(&build, "build", false, "build images before starting")

	buildCmd := &cobra.Command{
		Use:   "build [service...]",
		Short: "Build container service images",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			if err := platform.StackBuild(cmd.Context(), args); err != nil {
				return err
			}
			_, err = fmt.Fprintln(stdout, "container images built")
			return err
		},
	}

	downCmd := &cobra.Command{
		Use:   "down",
		Short: "Stop runtime backends",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			if err := platform.StackDown(cmd.Context()); err != nil {
				return err
			}
			_, err = fmt.Fprintln(stdout, "stack stopped")
			return err
		},
	}

	startCmd := serviceActionCommand(stdout, root, operatorURL, "start")
	stopCmd := serviceActionCommand(stdout, root, operatorURL, "stop")
	restartCmd := serviceActionCommand(stdout, root, operatorURL, "restart")

	var follow bool
	var tail int
	logsCmd := &cobra.Command{
		Use:   "logs [service...]",
		Short: "Show service logs",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			lines, err := platform.StackLogs(cmd.Context(), args, follow, tail)
			if err != nil {
				return err
			}
			for line := range lines {
				if _, err := fmt.Fprint(stdout, line); err != nil {
					return err
				}
			}
			return nil
		},
	}
	logsCmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow logs")
	logsCmd.Flags().IntVarP(&tail, "tail", "n", 0, logTailUsage)

	var devBuild bool
	var devDetach bool
	devCmd := &cobra.Command{
		Use:   "dev",
		Short: "Run the local development stack",
		Long: "Run the local development stack, streaming logs from every service\n" +
			"regardless of runtime (container and local) into one foreground stream.\n\n" +
			"Press Ctrl-C to stop local-process services and log streaming; container\n" +
			"services remain running. Use `angee down` for a full shutdown. To restart or\n" +
			"stop a single service\n" +
			"while it runs, use `angee restart <name>` or `angee stop <name>` from\n" +
			"another shell.\n\n" +
			"When a job fails, or the runtime skips services or jobs because a\n" +
			"dependency failed, dev prints a summary once the jobs finish and exits\n" +
			"non-zero. With -d it waits for the jobs before returning, up to\n" +
			"ANGEE_JOB_TIMEOUT (default 30m); the stack keeps running either way.\n\n" +
			"Examples:\n" +
			"  angee dev            # bring everything up and stream all logs\n" +
			"  angee dev --build    # rebuild container images first, then stream\n" +
			"  angee dev -d         # start the stack in the background, wait for its jobs",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			if devDetach {
				if err := platform.StackDev(cmd.Context(), devBuild); err != nil {
					return err
				}
				if _, err := fmt.Fprintln(stdout, "dev stack started in background"); err != nil {
					return err
				}
				return service.CheckDevJobs(cmd.Context(), platform, cmd.ErrOrStderr())
			}
			return platform.StackDevForeground(cmd.Context(), devBuild, stdout, cmd.ErrOrStderr())
		},
	}
	devCmd.Flags().BoolVar(&devBuild, "build", false, "build container images before starting")
	devCmd.Flags().BoolVarP(&devDetach, "detach", "d", false, "start the stack in the background and return")

	return []*cobra.Command{buildCmd, upCmd, devCmd, downCmd, startCmd, stopCmd, restartCmd, logsCmd}
}

func serviceActionCommand(stdout io.Writer, root, operatorURL *string, action string) *cobra.Command {
	return &cobra.Command{
		Use:   action + " <service>...",
		Short: action + " services",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			switch action {
			case "up":
				err = platform.ServiceUp(cmd.Context(), args)
			case "start":
				err = platform.ServiceStart(cmd.Context(), args)
			case "stop":
				err = platform.ServiceStop(cmd.Context(), args)
			case "restart":
				err = platform.ServiceRestart(cmd.Context(), args)
			}
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(stdout, "services %s\n", actionPast(action))
			return err
		},
	}
}

func actionPast(action string) string {
	switch action {
	case "up":
		return "brought up"
	case "start":
		return "started"
	case "stop":
		return "stopped"
	case "restart":
		return "restarted"
	default:
		return action
	}
}

func serviceCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	cmd := &cobra.Command{Use: "service", Short: "Manage services"}
	cmd.AddCommand(serviceInitCommand(stdout, root, operatorURL))
	cmd.AddCommand(serviceCreateCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(serviceUpdateCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(serviceDestroyCommand(stdout, root, operatorURL))
	cmd.AddCommand(serviceListCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(serviceActionCommand(stdout, root, operatorURL, "up"))
	cmd.AddCommand(serviceActionCommand(stdout, root, operatorURL, "start"))
	cmd.AddCommand(serviceActionCommand(stdout, root, operatorURL, "stop"))
	cmd.AddCommand(serviceActionCommand(stdout, root, operatorURL, "restart"))
	cmd.AddCommand(serviceLogsCommand(stdout, root, operatorURL))
	return cmd
}

// logTailUsage is the help of the logs commands' -n/--tail flag.
const logTailUsage = "lines to show from the end of each log; 0 shows 200. A local service or job holds its last 1000 lines (its full output is in run/logs/<name>.log), and --follow replays at most 256 of them"

func serviceLogsCommand(stdout io.Writer, root, operatorURL *string) *cobra.Command {
	var follow bool
	var tail int
	cmd := &cobra.Command{
		Use:   "logs <name>",
		Short: "Show service logs",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			logs, err := platform.StackLogs(cmd.Context(), args, follow, tail)
			if err != nil {
				return err
			}
			for line := range logs {
				if _, err := fmt.Fprint(stdout, line); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow logs")
	cmd.Flags().IntVarP(&tail, "tail", "n", 0, logTailUsage)
	return cmd
}

func jobCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	cmd := &cobra.Command{Use: "job", Short: "Manage jobs"}
	cmd.AddCommand(jobListCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(jobRunCommand(stdout, root, operatorURL))
	cmd.AddCommand(jobLogsCommand(stdout, root, operatorURL))
	return cmd
}

func jobLogsCommand(stdout io.Writer, root, operatorURL *string) *cobra.Command {
	var follow bool
	var tail int
	cmd := &cobra.Command{
		Use:   "logs <name>",
		Short: "Show the output of a job's last run",
		Long: "Show the last lines of a job's last run (200 unless -n says otherwise),\n" +
			"as the runtime holds it: the process-compose log buffer for a local job,\n" +
			"the exited container for a container job. Isolated held jobs read their\n" +
			"durable operation output. Native supervisor output lasts until the\n" +
			"stack goes down; a local job's output is also written to\n" +
			"run/logs/<name>.log under the stack root.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			logs, err := platform.StackLogs(cmd.Context(), args, follow, tail)
			if err != nil {
				return err
			}
			for line := range logs {
				if _, err := fmt.Fprint(stdout, line); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow logs")
	cmd.Flags().IntVarP(&tail, "tail", "n", 0, logTailUsage)
	return cmd
}

func jobListCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List jobs",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			jobs, _, err := platform.JobList(cmd.Context(), query.Args{})
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, jobs)
			}
			for _, job := range jobs {
				if _, err := fmt.Fprintln(stdout, listRow(job.Name, job.Runtime, jobStatusText(job), job.Reason)); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// jobStatusText renders a job's status with the exit status of a finished run,
// such as `failed (exit 1)`.
func jobStatusText(job api.JobState) string {
	if job.ExitCode == nil {
		return job.Status
	}
	return fmt.Sprintf("%s (exit %d)", job.Status, *job.ExitCode)
}

// listRow joins the tab-separated columns of a list line, leaving out empty
// trailing columns: a missing reason, or a status an older operator does not
// report.
func listRow(columns ...string) string {
	for len(columns) > 0 && columns[len(columns)-1] == "" {
		columns = columns[:len(columns)-1]
	}
	return strings.Join(columns, "\t")
}

func jobRunCommand(stdout io.Writer, root, operatorURL *string) *cobra.Command {
	var inputValues []string
	var chainedRestart bool
	cmd := &cobra.Command{
		Use:   "run <name>",
		Short: "Run a job",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			inputs, err := parseKeyValues(inputValues)
			if err != nil {
				return err
			}
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			op, err := platform.JobRunStart(cmd.Context(), args[0], inputs, chainedRestart)
			if err != nil {
				return err
			}
			for op.Status == api.JobRunPending || op.Status == api.JobRunRunning {
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-time.After(200 * time.Millisecond):
				}
				op, err = platform.JobRunGet(cmd.Context(), op.ID)
				if err != nil {
					return err
				}
			}
			if len(op.Output) > 0 {
				if _, writeErr := io.WriteString(stdout, op.Output); writeErr != nil {
					return writeErr
				}
			}
			if op.Status == api.JobRunFailed {
				return errors.New(op.Error)
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&inputValues, "input", nil, "job input K=V")
	cmd.Flags().BoolVar(&chainedRestart, "chained-restart", false, "restart all downstream jobs and services after success")
	return cmd
}

func serviceInitCommand(stdout io.Writer, root, operatorURL *string) *cobra.Command {
	var req api.ServiceInitRequest
	var env []string
	cmd := &cobra.Command{
		Use:   "init <name>",
		Short: "Add a service to angee.yaml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req.Name = args[0]
			parsedEnv, err := parseKeyValues(env)
			if err != nil {
				return err
			}
			req.Env = parsedEnv
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			if err := platform.ServiceInit(cmd.Context(), req); err != nil {
				return err
			}
			_, err = fmt.Fprintf(stdout, "service %s added\n", req.Name)
			return err
		},
	}
	bindServiceFlags(cmd, &req, &env)
	cmd.Flags().BoolVar(&req.Start, "start", false, "start service after adding it")
	return cmd
}

func serviceUpdateCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	var req api.ServiceInitRequest
	var env []string
	var fromTemplate, dryRun, overwrite, interactive bool
	var inputValues []string
	cmd := &cobra.Command{
		Use:   "update <name>",
		Short: "Update a service in angee.yaml or re-render its template",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req.Name = args[0]
			if err := requireUpdateInteractiveMode(cmd, interactive); err != nil {
				return err
			}
			if !fromTemplate && (interactive || cmd.Flags().Changed("answers")) {
				return fmt.Errorf("--interactive and --answers only apply with --template")
			}
			if !fromTemplate && (dryRun || overwrite || len(inputValues) != 0) {
				return fmt.Errorf("--input, --dry-run, and --overwrite only apply with --template")
			}
			if fromTemplate {
				for _, flag := range []string{"runtime", "image", "command", "mount", "env", "port", "workdir"} {
					if cmd.Flags().Changed(flag) {
						return fmt.Errorf("--%s cannot be combined with --template", flag)
					}
				}
				inputs, err := parseKeyValues(inputValues)
				if err != nil {
					return err
				}
				platform, err := localPlatform(root, operatorURL)
				if err != nil {
					return err
				}
				inputs, err = resolveUpdateTemplateInputs(cmd, inputs, interactive, "service", req.Name,
					func(ctx context.Context) (api.TemplateInputsResponse, error) {
						return platform.ServiceTemplateInputs(ctx, req.Name)
					})
				if err != nil {
					return err
				}
				result, err := platform.ServiceUpdateFromTemplate(cmd.Context(), req.Name, api.ServiceUpdateTemplateRequest{Inputs: inputs, DryRun: dryRun, Overwrite: overwrite})
				if err != nil {
					return err
				}
				if *jsonOutput {
					return writeJSON(stdout, result)
				}
				for _, change := range result.Changes {
					if _, err := fmt.Fprintf(stdout, "  %s %s\n", change.Kind, change.Path); err != nil {
						return err
					}
				}
				for _, conflict := range result.Conflicts {
					if _, err := fmt.Fprintf(stdout, "  conflict %s (%s)\n", conflict.Path, conflict.Reason); err != nil {
						return err
					}
				}
				if !result.Changed && len(result.Conflicts) == 0 {
					_, err = fmt.Fprintf(stdout, "service %s template up to date\n", req.Name)
					return err
				}
				if dryRun {
					_, err = fmt.Fprintf(stdout, "dry run: service %s template output not written\n", req.Name)
					return err
				}
				_, err = fmt.Fprintf(stdout, "service %s updated from template\n", req.Name)
				return err
			}
			if len(env) > 0 {
				parsedEnv, err := parseKeyValues(env)
				if err != nil {
					return err
				}
				req.Env = parsedEnv
			}
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			if err := platform.ServiceUpdate(cmd.Context(), req); err != nil {
				return err
			}
			_, err = fmt.Fprintf(stdout, "service %s updated\n", req.Name)
			return err
		},
	}
	bindServiceFlags(cmd, &req, &env)
	cmd.Flags().BoolVar(&fromTemplate, "template", false, "re-render the service from its recorded Copier template")
	cmd.Flags().StringArrayVar(&inputValues, "input", nil, "with --template, override template input K=V")
	cmd.Flags().StringArray("answers", nil, "with --template, load template answers YAML (repeatable)")
	cmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "with --template, review recorded template inputs before re-rendering")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "with --template, report changes without writing")
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "with --template, replace conflicting local changes")
	return cmd
}

func serviceDestroyCommand(stdout io.Writer, root, operatorURL *string) *cobra.Command {
	var stop bool
	cmd := &cobra.Command{
		Use:   "destroy <name>",
		Short: "Remove a service from angee.yaml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			if err := platform.ServiceDestroy(cmd.Context(), args[0], stop); err != nil {
				return err
			}
			_, err = fmt.Fprintf(stdout, "service %s removed\n", args[0])
			return err
		},
	}
	cmd.Flags().BoolVar(&stop, "stop", true, "stop the service before removing it")
	return cmd
}

func serviceListCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List services",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			services, _, err := platform.ServiceList(cmd.Context(), query.Args{})
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, services)
			}
			for _, service := range services {
				if _, err := fmt.Fprintln(stdout, listRow(service.Name, service.Runtime, serviceStatusText(service), service.Reason)); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// serviceStatusText renders a service's runtime state, `failed (exit 1)` for a
// failed service (the runtime calls an exited process `Completed` whatever its
// exit status), or `restarting (exit 1, 3 restarts)` for one the runtime is
// restarting. A service that runs after restarts shows their count, such as
// `running (3 restarts)`.
func serviceStatusText(state api.ServiceState) string {
	switch state.Outcome {
	case api.JobFailed:
		if state.ExitCode == nil {
			return api.JobFailed
		}
		return fmt.Sprintf("%s (exit %d)", api.JobFailed, *state.ExitCode)
	case api.ServiceRestarting:
		return service.RestartingText(state.ExitCode, state.Restarts)
	}
	switch {
	case state.Restarts == 1:
		return state.Status + " (1 restart)"
	case state.Restarts > 1:
		return fmt.Sprintf("%s (%d restarts)", state.Status, state.Restarts)
	}
	return state.Status
}

func bindServiceFlags(cmd *cobra.Command, req *api.ServiceInitRequest, env *[]string) {
	cmd.Flags().StringVar(&req.Runtime, "runtime", "", "service runtime: container or local")
	cmd.Flags().StringVar(&req.Image, "image", "", "container image")
	cmd.Flags().StringArrayVar(&req.Command, "command", nil, "command argument, repeat for each arg")
	cmd.Flags().StringArrayVar(&req.Mounts, "mount", nil, "mount URI")
	cmd.Flags().StringArrayVar(env, "env", nil, "environment variable K=V")
	cmd.Flags().StringArrayVar(&req.Ports, "port", nil, "port mapping")
	cmd.Flags().StringVar(&req.Workdir, "workdir", "", "working directory URI or path")
}

func parseKeyValues(values []string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for _, value := range values {
		key, val, ok := strings.Cut(value, "=")
		if !ok || strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("expected K=V, got %q", value)
		}
		out[key] = val
	}
	return out, nil
}

func stackInitError(template string, err error) error {
	var paths []string
	var opErr *service.OperationError
	if errors.As(err, &opErr) && opErr.Cause == service.CauseStackRootExists {
		paths = opErr.Paths
	} else if remote, ok := platformclient.AsConflict(err, service.CauseStackRootExists); ok {
		paths = remote.Body.Paths
	}
	if len(paths) != 1 {
		return err
	}
	return fmt.Errorf("stack template %s already exists as %s; use --force to overwrite or `angee stack update` to update", template, displayPath(paths[0]))
}

func resolveStackTemplateInputs(cmd *cobra.Command, platform service.API, template string, provided map[string]string, yes bool) (map[string]string, error) {
	layered, err := loadTemplateInputValues(cmd, provided, nil)
	if err != nil {
		return nil, err
	}
	// Filesystem-path templates (absolute, or containing ".." segments) exist
	// only locally and are rejected by Template()'s introspection guard, which
	// is reachable over REST/GraphQL. StackInit resolves such paths directly,
	// so skip descriptor-derived prompting for them and rely on --input/--yes
	// for any non-default inputs.
	if filepath.IsAbs(template) || strings.Contains(template, "..") {
		return layered.Explicit(), nil
	}
	// Derive the interactive questions from the template descriptor, which is
	// served identically over local, REST, and GraphQL transports — so this
	// works against `--operator` too. desc.Inputs is in template question order.
	//
	// These callers always init a STACK template. Template() infers the kind
	// from the ref's first path segment, so a bare name like "dev" needs the
	// "stacks/" family prefix to resolve as a stack template (mirroring
	// resolveTemplate's kind+"s" family). Already-qualified or remote refs
	// contain "/" and pass through unchanged.
	ref := template
	if !strings.Contains(ref, "/") {
		ref = "stacks/" + ref
	}
	desc, err := platform.Template(cmd.Context(), ref)
	if err != nil {
		return nil, err
	}
	result, err := inputform.Run(cmd.Context(), inputform.Request{
		Title:    "Initialize stack " + ref,
		Inputs:   desc.Inputs,
		Provided: layered.Values,
		Origins:  layered.Origins,
		Mode:     inputform.DetectMode(yes, cmd.InOrStdin() == os.Stdin && stdinIsTerminal(), os.Getenv),
		In:       cmd.InOrStdin(),
		Out:      cmd.OutOrStdout(),
		Err:      cmd.ErrOrStderr(),
	})
	if err != nil {
		return nil, err
	}
	return result.Explicit(), nil
}

func templateInputChoiceValues(input api.TemplateInputDescriptor) []string {
	values := make([]string, len(input.Choices))
	for i, choice := range input.Choices {
		values[i] = choice.Value
	}
	return values
}

// wrappedTemplateHelp shares the form's 78-column help layout with template get.
func wrappedTemplateHelp(help string, indent int) string {
	return inputform.WrappedHelp(help, indent)
}

func displayPath(path string) string {
	cwd, err := os.Getwd()
	if err != nil {
		return path
	}
	rel, err := filepath.Rel(cwd, path)
	if err != nil {
		return path
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		if rel == "." {
			return rel
		}
		return path
	}
	return rel
}

func localPlatform(root, operatorURL *string) (service.API, error) {
	return localPlatformForRoot(root, operatorURL, true)
}

func localPlatformForRoot(root, operatorURL *string, resolveControlRoot bool) (service.API, error) {
	if operatorURL != nil && *operatorURL != "" {
		return platformclient.New(*operatorURL), nil
	}
	selected := *root
	if resolveControlRoot {
		resolved, err := stackroot.Resolve(selected)
		if err != nil {
			return nil, err
		}
		selected = resolved
	}
	return newLocalPlatform(selected)
}

func newLocalPlatform(root string) (*service.Platform, error) {
	return service.New(root, service.WithInteractive(stdinIsTerminal()))
}

func stdinIsTerminal() bool {
	return term.IsTerminal(os.Stdin.Fd())
}

// initPlatform selects the platform for stack-init commands. When an operator
// URL is configured but the operator is not reachable, init falls back to an
// in-process local platform instead of failing: init is a bootstrap command
// that only renders template files into a new root, so running it locally is a
// safe default (and often the only option, since the operator for that root may
// not exist yet). A reachable operator, and the no-operator case, behave
// exactly like localPlatformForRoot with resolveControlRoot=false.
func initPlatform(ctx context.Context, root, operatorURL *string, stderr io.Writer) (service.API, error) {
	if operatorURL == nil || *operatorURL == "" {
		return localPlatformForRoot(root, operatorURL, false)
	}
	client := platformclient.New(*operatorURL)
	if err := client.Ping(ctx); err != nil {
		if ctx.Err() != nil {
			// The caller's context was canceled (Ctrl-C / SIGTERM), not the
			// operator refusing the probe. Surface the interruption instead of
			// silently creating a local stack the user tried to abort.
			return nil, err
		}
		_, _ = fmt.Fprintf(stderr, "angee: operator at %s is not reachable (%v); running init locally\n", *operatorURL, err)
		return newLocalPlatform(*root)
	}
	return client, nil
}

func sourceCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	cmd := &cobra.Command{Use: "source", Short: "Manage sources"}
	cmd.AddCommand(sourceDiffCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(&cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List sources",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			sources, _, err := platform.SourceList(cmd.Context(), query.Args{})
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, sources)
			}
			for _, source := range sources {
				exists := "missing"
				if source.Exists {
					exists = "ready"
				}
				if _, err := fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", source.Name, source.Kind, exists, source.Path); err != nil {
					return err
				}
			}
			return nil
		},
	})
	cmd.AddCommand(sourceOneCommand(stdout, root, operatorURL, jsonOutput, "fetch"))
	cmd.AddCommand(sourceOneCommand(stdout, root, operatorURL, jsonOutput, "status"))
	cmd.AddCommand(sourceOneCommand(stdout, root, operatorURL, jsonOutput, "pull"))
	cmd.AddCommand(sourcePushCommand(stdout, root, operatorURL, jsonOutput))
	return cmd
}

func sourceOneCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool, action string) *cobra.Command {
	return &cobra.Command{
		Use:   action + " <name>",
		Short: action + " a source",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			var state api.SourceState
			switch action {
			case "fetch":
				state, err = platform.SourceFetch(cmd.Context(), args[0])
			case "status":
				state, err = platform.SourceStatus(cmd.Context(), args[0])
			case "pull":
				state, err = platform.SourcePull(cmd.Context(), args[0])
			}
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, state)
			}
			exists := "missing"
			if state.Exists {
				exists = "ready"
			}
			_, err = fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", state.Name, state.Kind, exists, state.Path)
			return err
		},
	}
}

func sourcePushCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	var ref string
	cmd := &cobra.Command{
		Use:   "push <name>",
		Short: "push a source",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			state, err := platform.SourcePush(cmd.Context(), args[0], ref)
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, state)
			}
			_, err = fmt.Fprintf(stdout, "%s\t%s\tready\t%s\n", state.Name, state.Kind, state.Path)
			return err
		},
	}
	cmd.Flags().StringVar(&ref, "ref", "", "ref to push")
	return cmd
}

func workspaceCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	cmd := &cobra.Command{Use: "workspace", Aliases: []string{"ws"}, Short: "Manage workspaces"}
	cmd.AddCommand(workspaceCreateCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(workspaceUpdateCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(workspaceListCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(workspaceGetCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(workspaceStatusCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(workspaceDestroyCommand(stdout, root, operatorURL))
	cmd.AddCommand(workspaceLogsCommand(stdout, root, operatorURL))
	cmd.AddCommand(workspaceGitCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(workspacePushCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(workspaceSyncBaseCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(workspaceRepairCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(workspaceOpenCommand(stdout, root, operatorURL))
	cmd.AddCommand(workspacePreflightCommand(stdout, root, operatorURL, jsonOutput))
	cmd.AddCommand(workspaceSourceCommand(stdout, root, operatorURL, jsonOutput))
	return cmd
}

func workspaceUpdateCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	var ttl string
	var inputValues []string
	var overwrite, interactive bool
	cmd := &cobra.Command{
		Use:   "update <name>",
		Short: "Update workspace metadata",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireUpdateInteractiveMode(cmd, interactive); err != nil {
				return err
			}
			inputs, err := parseKeyValues(inputValues)
			if err != nil {
				return err
			}
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			ref, err := updateWorkspaceFromTemplate(cmd, platform, args[0], api.WorkspaceUpdateRequest{Inputs: inputs, TTL: ttl, Overwrite: overwrite}, interactive)
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, ref)
			}
			_, err = fmt.Fprintf(stdout, "workspace %s updated\n", ref.Name)
			return err
		},
	}
	cmd.Flags().StringVar(&ttl, "ttl", "", "workspace TTL")
	cmd.Flags().StringArrayVar(&inputValues, "input", nil, "workspace input K=V")
	cmd.Flags().StringArray("answers", nil, "template answers YAML file (repeatable; later files override earlier ones)")
	cmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "review recorded template inputs before re-rendering")
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "replace conflicting locally modified template files")
	return cmd
}

func workspaceLogsCommand(stdout io.Writer, root, operatorURL *string) *cobra.Command {
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs [name]",
		Short: "Deprecated: a workspace has no logs of its own",
		Long: "Deprecated (angee-operator#110): a workspace is files and has no logs of its own, so this prints nothing. " +
			"Read the logs of the services and jobs that mount the workspace with `angee logs <service>`. The command is removed in a later release.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, name, err := workspaceTarget(args, root, operatorURL, "logs")
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "angee: `workspace logs` is deprecated: a workspace has no logs of its own (angee-operator#110); use `angee logs <service>` for the services and jobs that mount it"); err != nil {
				return err
			}
			logs, err := platform.WorkspaceLogs(cmd.Context(), name, follow)
			if err != nil {
				return err
			}
			for line := range logs {
				if _, err := fmt.Fprint(stdout, line); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "follow logs")
	return cmd
}

func workspaceGitCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "git <name>",
		Short: "Show workspace git status",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			states, err := platform.WorkspaceGitStatus(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, states)
			}
			for _, state := range states {
				ref := state.CurrentRef
				if ref == "" {
					ref = state.Ref
				}
				stateText := state.State
				if stateText == "" {
					stateText = "clean"
					if state.Dirty {
						stateText = "dirty"
					}
				}
				if state.UnpushedReason != "" {
					stateText += " " + state.UnpushedReason
				}
				if conflict := conflictDetail(state.JJSlotState); conflict != "" {
					stateText += " " + conflict
				}
				if _, err := fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", state.Slot, ref, stateText, state.Path); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func workspacePushCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	var ref string
	cmd := &cobra.Command{
		Use:   "push <name>",
		Short: "Push workspace sources",
		Long: "Push each slot whose manifest names a mode (worktree, clone or jj); a slot that names no mode, and a jj slot of a local store, is skipped. " +
			"A git slot pushes its branch; a jj slot is published under --ref, else its manifest branch, to the remote git pushes that branch to. " +
			"Every slot is checked before any is pushed, and a slot with nothing of its own is left alone.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			states, err := platform.WorkspacePush(cmd.Context(), args[0], ref)
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, states)
			}
			for _, state := range states {
				ref := state.CurrentRef
				if ref == "" {
					ref = state.Ref
				}
				if _, err := fmt.Fprintf(stdout, "%s\t%s\t%s\n", state.Slot, ref, state.Path); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&ref, "ref", "", "ref to push (for a jj slot, the branch to publish under)")
	return cmd
}

func workspaceSyncBaseCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	var merge bool
	var rebase bool
	cmd := &cobra.Command{
		Use:   "sync-base [name]",
		Short: "Update workspace sources from their base ref without changing branches",
		Long: "Update each workspace slot whose manifest names a mode that syncs (worktree or jj) from its base ref; " +
			"a slot that names no mode is skipped. With neither flag, each slot is synced its own way: " +
			"a git worktree by merging, a jj slot by rebasing. --merge is refused for a workspace with a slot that names mode jj.\n\n" +
			"Example:\n  angee workspace sync-base feature-a\n  angee workspace sync-base feature-a --rebase",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if merge && rebase {
				return fmt.Errorf("choose only one of --merge or --rebase")
			}
			// No flag sends no method, so the operator picks each slot's own
			// sync (plan D11) and can tell an explicit --merge from the
			// default.
			method := ""
			switch {
			case merge:
				method = "merge"
			case rebase:
				method = "rebase"
			}
			platform, name, err := workspaceTarget(args, root, operatorURL, "sync-base")
			if err != nil {
				return err
			}
			states, err := platform.WorkspaceSyncBase(cmd.Context(), name, method)
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, states)
			}
			for _, state := range states {
				ref := state.CurrentRef
				if ref == "" {
					ref = state.Ref
				}
				stateText := state.State
				if conflict := conflictDetail(state.JJSlotState); conflict != "" {
					stateText += " " + conflict
				}
				if _, err := fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", state.Slot, ref, stateText, state.Path); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&merge, "merge", false, "merge the base ref into each git worktree's branch (git's default; refused with a jj slot)")
	cmd.Flags().BoolVar(&rebase, "rebase", false, "rebase each slot onto its base ref (a jj slot's default)")
	return cmd
}

func workspaceRepairCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "repair [name]",
		Short: "Materialize declared source slots missing from a workspace",
		Long: "Materialize each source slot declared for the workspace in angee.yaml whose\n" +
			"path is missing, the way `workspace create` cuts it. Slots already on disk\n" +
			"are left untouched and reported as ok, or as needs-attention when they are\n" +
			"dirty, diverged or on the wrong branch. Prints one line per slot:\n" +
			"slot, action (created, ok, needs-attention, failed), reason, path.\n" +
			"Exits non-zero when a slot could not be materialized.",
		Example: "  angee workspace repair feature-a\n  angee --json workspace repair feature-a",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, name, err := workspaceTarget(args, root, operatorURL, "repair")
			if err != nil {
				return err
			}
			// A repair that ran returns its result alongside the error naming
			// failed slots: print the result, then return the error.
			result, err := platform.WorkspaceRepair(cmd.Context(), name)
			var repairErr *service.WorkspaceRepairError
			if err != nil && !errors.As(err, &repairErr) {
				return err
			}
			if *jsonOutput {
				if writeErr := writeJSON(stdout, result); writeErr != nil {
					return writeErr
				}
				return err
			}
			for _, warning := range result.Warnings {
				logctx.From(cmd.Context()).Warn(warning)
			}
			if len(result.Slots) == 0 {
				_, writeErr := fmt.Fprintf(stdout, "workspace %s declares no source slots\n", result.Workspace)
				return writeErr
			}
			for _, slot := range result.Slots {
				if _, writeErr := fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", slot.Slot, slot.Action, slot.Reason, slot.Path); writeErr != nil {
					return writeErr
				}
			}
			return err
		},
	}
}

func workspaceCreateCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	var req api.WorkspaceCreateRequest
	var inputs []string
	var yes, interactive bool
	cmd := &cobra.Command{
		Use:   "create <name> --template <template>",
		Short: "Create a workspace",
		Long: "Create a workspace from a template. The form appears when required inputs\n" +
			"are missing or invalid on a terminal, or with --interactive. Piped stdin\n" +
			"prompts only for unresolved inputs; --yes accepts defaults without prompts.\n\n" +
			"Example:\n  angee workspace create feature --template dev-pr --answers answers.yml",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode, err := createTemplateFormMode(cmd, yes, interactive)
			if err != nil {
				return err
			}
			req.Name = args[0]
			if req.Template == "" {
				return fmt.Errorf("--template is required")
			}
			parsedInputs, err := parseKeyValues(inputs)
			if err != nil {
				return err
			}
			req.Inputs = parsedInputs
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			req.Inputs, err = resolveWorkspaceTemplateInputs(cmd, platform, req, mode, interactive)
			if err != nil {
				return err
			}
			ref, err := platform.WorkspaceCreate(cmd.Context(), req)
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, ref)
			}
			for _, warning := range ref.Warnings {
				logctx.From(cmd.Context()).Warn(warning)
			}
			_, err = fmt.Fprintf(stdout, "workspace %s created at %s\n", ref.Name, ref.Path)
			return err
		},
	}
	cmd.Flags().StringArrayVar(&inputs, "input", nil, "template input K=V")
	cmd.Flags().StringArray("answers", nil, "template answers YAML file (repeatable; later files override earlier ones)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "accept template defaults and run non-interactively (no form)")
	cmd.Flags().BoolVarP(&interactive, "interactive", "i", false, "review all template inputs in the form (requires a terminal)")
	cmd.Flags().StringVarP(&req.Template, "template", "t", "", "workspace template (name, name@ref, <repo>//<path>[@ref] with an owner/repo or git URL, GitHub URL, or absolute path)")
	cmd.Flags().StringVar(&req.TTL, "ttl", "", "workspace TTL")
	cmd.Flags().BoolVar(&req.Sync, "sync", false, "reconcile leftover worktree state from a failed create instead of failing")
	return cmd
}

func workspaceListCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List workspaces",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			refs, _, err := platform.WorkspaceList(cmd.Context(), query.Args{})
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, refs)
			}
			for _, ref := range refs {
				if _, err := fmt.Fprintf(stdout, "%s\t%s\t%s\n", ref.Name, ref.Template, ref.Path); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func workspaceGetCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "get <name>",
		Short: "Show a workspace",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			ref, err := platform.WorkspaceGet(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, ref)
			}
			_, err = fmt.Fprintf(stdout, "%s\t%s\t%s\n", ref.Name, ref.Template, ref.Path)
			return err
		},
	}
}

func workspaceStatusCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "status [name]",
		Short: "Show full workspace status",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, name, err := workspaceStatusTarget(args, root, operatorURL)
			if err != nil {
				return err
			}
			status, err := platform.WorkspaceStatus(cmd.Context(), name)
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, status)
			}
			return writeWorkspaceStatus(stdout, status)
		},
	}
}

func workspaceStatusTarget(args []string, root, operatorURL *string) (service.API, string, error) {
	return workspaceTarget(args, root, operatorURL, "status")
}

func workspaceTarget(args []string, root, operatorURL *string, command string) (service.API, string, error) {
	if len(args) == 1 {
		platform, err := localPlatform(root, operatorURL)
		return platform, args[0], err
	}
	if operatorURL != nil && *operatorURL != "" {
		return nil, "", fmt.Errorf("workspace %s requires a workspace name in remote operator mode", command)
	}
	currentRoot, name, ok, err := enclosingWorkspace()
	if err != nil {
		return nil, "", err
	}
	if ok {
		platform, err := newLocalPlatform(currentRoot)
		return platform, name, err
	}
	return nil, "", fmt.Errorf("workspace %s requires a workspace name unless run from inside ANGEE_ROOT/workspaces/<name>", command)
}

func enclosingWorkspace() (root string, name string, ok bool, err error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", false, err
	}
	dir, err := filepath.Abs(cwd)
	if err != nil {
		return "", "", false, err
	}
	for {
		parent := filepath.Dir(dir)
		if filepath.Base(parent) == "workspaces" {
			candidateRoot := filepath.Dir(parent)
			if _, err := os.Stat(filepath.Join(candidateRoot, "angee.yaml")); err == nil {
				return candidateRoot, filepath.Base(dir), true, nil
			}
		}
		next := filepath.Dir(dir)
		if next == dir {
			break
		}
		dir = next
	}
	return "", "", false, nil
}

func writeWorkspaceStatus(stdout io.Writer, status api.WorkspaceStatusResponse) error {
	if _, err := fmt.Fprintf(stdout, "workspace\t%s\t%s\n", status.Name, status.State); err != nil {
		return err
	}
	if status.Error != "" {
		if _, err := fmt.Fprintf(stdout, "error\t%s\n", status.Error); err != nil {
			return err
		}
	}
	rows := []struct {
		key   string
		value string
	}{
		{key: "path", value: status.Path},
		{key: "template", value: status.Template},
		{key: "ttl", value: status.TTL},
	}
	for _, row := range rows {
		if row.value == "" {
			continue
		}
		if _, err := fmt.Fprintf(stdout, "%s\t%s\n", row.key, row.value); err != nil {
			return err
		}
	}
	if status.TTLExpiresAt != nil {
		if _, err := fmt.Fprintf(stdout, "ttl_expires_at\t%s\n", status.TTLExpiresAt.Format(time.RFC3339)); err != nil {
			return err
		}
	}
	if status.ProcessComposePort > 0 {
		if _, err := fmt.Fprintf(stdout, "process_compose_port\t%d\n", status.ProcessComposePort); err != nil {
			return err
		}
	}
	if status.PlaywrightMCPName != "" {
		if _, err := fmt.Fprintf(stdout, "playwright_mcp_name\t%s\n", status.PlaywrightMCPName); err != nil {
			return err
		}
	}
	if status.PlaywrightMCPURL != "" {
		if _, err := fmt.Fprintf(stdout, "playwright_mcp_url\t%s\n", status.PlaywrightMCPURL); err != nil {
			return err
		}
	}
	if len(status.Sources) > 0 {
		if _, err := fmt.Fprintln(stdout, "sources"); err != nil {
			return err
		}
		for _, source := range status.Sources {
			ref := source.CurrentRef
			if ref == "" {
				ref = source.Ref
			}
			detail := source.State
			if source.UnpushedReason != "" {
				detail += " " + source.UnpushedReason
			}
			if source.Upstream != "" {
				detail += " upstream=" + source.Upstream
			}
			if source.Ahead > 0 || source.Behind > 0 {
				detail += fmt.Sprintf(" ahead=%d behind=%d", source.Ahead, source.Behind)
			}
			if conflict := conflictDetail(source.JJSlotState); conflict != "" {
				detail += " " + conflict
			}
			if _, err := fmt.Fprintf(stdout, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\n", source.Slot, source.Source, source.Kind, source.Mode, ref, detail, source.Path); err != nil {
				return err
			}
		}
	}
	if len(status.MountedBy) > 0 {
		if _, err := fmt.Fprintln(stdout, "mounted_by"); err != nil {
			return err
		}
		for _, ref := range status.MountedBy {
			if _, err := fmt.Fprintf(stdout, "  %s\t%s\t%s\t%s\n", ref.Kind, ref.Name, ref.Field, ref.Value); err != nil {
				return err
			}
		}
	}
	return nil
}

// maxConflictPathsShown caps how many conflicted files a status line names;
// --json lists them all.
const maxConflictPathsShown = 10

// conflictDetail says that a jj slot holds a conflicted commit, naming up to
// maxConflictPathsShown of its conflicted files, or is "" for a slot that
// holds none. The files are named as vcs.NamePaths names them, so an escape
// sequence in a name stays off the terminal.
func conflictDetail(jj api.JJSlotState) string {
	if !jj.Conflicted {
		return ""
	}
	if len(jj.ConflictPaths) == 0 {
		return "conflicted"
	}
	return "conflicted: " + vcs.NamePaths(jj.ConflictPaths, maxConflictPathsShown)
}

func workspaceDestroyCommand(stdout io.Writer, root, operatorURL *string) *cobra.Command {
	var purge bool
	cmd := &cobra.Command{
		Use:   "destroy <name>",
		Short: "Destroy a workspace",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			if err := platform.WorkspaceDestroy(cmd.Context(), args[0], purge); err != nil {
				return err
			}
			_, err = fmt.Fprintf(stdout, "workspace %s destroyed\n", args[0])
			return err
		},
	}
	cmd.Flags().BoolVar(&purge, "purge", false, "remove workspace files")
	return cmd
}

func statusCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show declared stack state",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			status, err := platform.StackStatus(cmd.Context())
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, status)
			}
			if _, err := fmt.Fprintf(stdout, "%s\nroot: %s\nservices: %s\n", status.Name, status.Root, statusCountsText(len(status.Services), status.Summary.Services)); err != nil {
				return err
			}
			for _, name := range slices.Sorted(maps.Keys(status.Services)) {
				service := status.Services[name]
				if service.Outcome != api.JobFailed && service.Outcome != api.ServiceRestarting {
					continue
				}
				if _, err := fmt.Fprintln(stdout, "  "+listRow(name, serviceStatusText(service), service.Reason)); err != nil {
					return err
				}
			}
			_, err = fmt.Fprintf(stdout, "jobs: %s\nworkspaces: %d\n", statusCountsText(len(status.Jobs), status.Summary.Jobs), len(status.Workspaces))
			return err
		},
	}
}

// statusCountsText renders a declared count with its non-zero outcome counts,
// such as `8 (5 running, 3 skipped)`.
func statusCountsText(total int, counts api.StatusCounts) string {
	var outcomes []string
	for _, outcome := range []struct {
		label string
		count int
	}{
		{"running", counts.Running},
		{"completed", counts.Completed},
		{"failed", counts.Failed},
		{"restarting", counts.Restarting},
		{"skipped", counts.Skipped},
	} {
		if outcome.count > 0 {
			outcomes = append(outcomes, fmt.Sprintf("%d %s", outcome.count, outcome.label))
		}
	}
	if len(outcomes) == 0 {
		return strconv.Itoa(total)
	}
	return fmt.Sprintf("%d (%s)", total, strings.Join(outcomes, ", "))
}

func internalCommand(stdout io.Writer, root, operatorURL *string, jsonOutput *bool) *cobra.Command {
	internalCmd := &cobra.Command{
		Use:    "internal",
		Short:  "Internal development commands",
		Hidden: true,
	}
	stackCmd := &cobra.Command{Use: "stack", Short: "Internal stack commands"}
	stackCmd.AddCommand(&cobra.Command{
		Use:   "compile",
		Short: "Compile runtime backend files without starting processes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			compiled, err := platform.StackCompile(cmd.Context())
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, compiled)
			}
			text, err := compiled.Text()
			if err != nil {
				return err
			}
			_, err = fmt.Fprint(stdout, text)
			return err
		},
	})
	stackCmd.AddCommand(&cobra.Command{
		Use:   "prepare",
		Short: "Compile and write runtime backend files",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			platform, err := localPlatform(root, operatorURL)
			if err != nil {
				return err
			}
			compiled, err := platform.StackPrepare(cmd.Context())
			if err != nil {
				return err
			}
			if *jsonOutput {
				return writeJSON(stdout, compiled)
			}
			_, err = fmt.Fprintln(stdout, "runtime files prepared")
			return err
		},
	})
	internalCmd.AddCommand(stackCmd)
	return internalCmd
}

func operatorCommand(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:                "operator",
		Short:              "Run the Angee operator",
		Args:               cobra.ArbitraryArgs,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return operator.Execute(cmd.Context(), args, stdout, stderr)
		},
	}
}

func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func WithContext(cmd *cobra.Command, ctx context.Context) *cobra.Command {
	cmd.SetContext(ctx)
	return cmd
}
