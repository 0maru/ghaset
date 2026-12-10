package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/0maru/ghaset/internal/setup"
)

var version = "dev"

type commands struct {
	setup  func(context.Context, setup.Options, io.Writer, io.Writer) error
	remove func(context.Context, setup.RemoveOptions, io.Writer, io.Writer) error
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(runCLI(ctx, os.Args[1:], os.Stdout, os.Stderr, commands{setup: setup.Run, remove: setup.Remove}))
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer, run commands) int {
	if len(args) != 0 && args[0] == "remove" {
		return runRemove(ctx, args[1:], stdout, stderr, run)
	}
	var opts setup.Options
	var showVersion bool
	var messages bytes.Buffer
	flags := flag.NewFlagSet("ghaset", flag.ContinueOnError)
	flags.SetOutput(&messages)
	flags.StringVar(&opts.Org, "org", "", "GitHub organization login")
	flags.StringVar(&opts.Repo, "repo", "", "GitHub repository in OWNER/REPO form")
	flags.IntVar(&opts.Parallel, "parallel", 0, "Number of runner instances (required; 1-999)")
	flags.StringVar(&opts.Labels, "labels", "", "Additional comma-separated labels; inherited on rerun")
	flags.StringVar(&opts.RunnerGroup, "runner-group", "", "Existing organization runner group")
	flags.StringVar(&opts.NamePrefix, "name-prefix", "", "Runner name prefix; defaults to hostname")
	flags.StringVar(&opts.Root, "root", "", "Runner data directory; defaults to ~/ghaset-runners")
	flags.StringVar(&opts.RunnerVersion, "runner-version", "", "Initial runner package version; defaults to latest")
	flags.BoolVar(&opts.InstallDeps, "install-deps", false, "Run the official Linux OS dependency installer with sudo")
	flags.BoolVar(&opts.DryRun, "dry-run", false, "Show the plan without changes, subprocesses or network access")
	flags.BoolVar(&opts.Yes, "yes", false, "Apply the plan without asking for confirmation")
	flags.BoolVar(&showVersion, "version", false, "Print the ghaset version")
	flags.Usage = func() {
		fmt.Fprint(&messages, `ghaset — GitHub Actions self-hosted runner setup

Usage:
  ghaset --org ORGANIZATION --parallel N [options]
  ghaset --repo OWNER/REPOSITORY --parallel N [options]
  ghaset remove --org ORGANIZATION [--keep N] [options]

Examples:
  ghaset --org example-org --parallel 3
  ghaset --org example-org --parallel 5              # add two runners to that pool
  ghaset --repo example-org/app --parallel 2 --labels frontend
  ghaset --org example-org --parallel 4 --dry-run
  ghaset remove --org example-org --keep 3           # shrink the pool to three
  ghaset remove --org example-org                    # remove the whole pool

Run on the runner machine as a non-root user. Requires GitHub CLI (gh).
Linux uses systemd/sudo; macOS uses the user's LaunchAgent.
Authenticate with gh auth login or provide GH_TOKEN (including via op run).
The plan is shown for confirmation before it is applied; --yes skips the prompt.
Rerun the same target/root to resume, or with a larger --parallel to add runners.
Runners are removed only by ghaset remove; see ghaset remove --help.

Options:
`)
		flags.PrintDefaults()
	}
	if len(args) == 0 {
		flags.Usage()
		fmt.Fprint(stdout, messages.String())
		return 0
	}
	if code, done := parseFlags(flags, &messages, args, stdout, stderr); done {
		return code
	}
	if showVersion {
		fmt.Fprintln(stdout, "ghaset "+buildVersion())
		return 0
	}
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "labels" {
			opts.LabelsSet = true
		}
	})
	return finish(ctx, run.setup(ctx, opts, stdout, stderr), stderr,
		"Interrupted. Completed registrations are retained; rerun with the same settings.")
}

func runRemove(ctx context.Context, args []string, stdout, stderr io.Writer, run commands) int {
	var opts setup.RemoveOptions
	var messages bytes.Buffer
	flags := flag.NewFlagSet("ghaset remove", flag.ContinueOnError)
	flags.SetOutput(&messages)
	flags.StringVar(&opts.Org, "org", "", "GitHub organization login")
	flags.StringVar(&opts.Repo, "repo", "", "GitHub repository in OWNER/REPO form")
	flags.IntVar(&opts.Keep, "keep", 0, "Number of lowest-numbered runners to keep (0-999)")
	flags.StringVar(&opts.Root, "root", "", "Runner data directory; defaults to ~/ghaset-runners")
	flags.BoolVar(&opts.DryRun, "dry-run", false, "Show the plan without changes, subprocesses or network access")
	flags.BoolVar(&opts.Yes, "yes", false, "Remove without asking for confirmation")
	flags.Usage = func() {
		fmt.Fprint(&messages, `ghaset remove — remove runners that ghaset set up on this machine

Usage:
  ghaset remove --org ORGANIZATION [--keep N] [options]
  ghaset remove --repo OWNER/REPOSITORY [--keep N] [options]

Examples:
  ghaset remove --org example-org --dry-run
  ghaset remove --org example-org
  ghaset remove --org example-org --keep 2

For each runner, uninstalls its service, unregisters it from GitHub and deletes
its directory. Without --keep the whole pool is removed; --keep N leaves the
N lowest-numbered runners. Runners that are running a job are not removed.
Use the same --root as during setup. Rerun the same command after a failure.

Options:
`)
		flags.PrintDefaults()
	}
	if len(args) == 0 {
		flags.Usage()
		fmt.Fprint(stdout, messages.String())
		return 0
	}
	if code, done := parseFlags(flags, &messages, args, stdout, stderr); done {
		return code
	}
	return finish(ctx, run.remove(ctx, opts, stdout, stderr), stderr,
		"Interrupted. Rerun the same command to finish the removal.")
}

// parseFlags reports the exit code and true when the command must stop here.
func parseFlags(flags *flag.FlagSet, messages *bytes.Buffer, args []string, stdout, stderr io.Writer) (int, bool) {
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, messages.String())
			return 0, true
		}
		fmt.Fprint(stderr, messages.String())
		return 2, true
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "ghaset: unexpected argument %q; use --org or --repo, or the remove command\n", flags.Arg(0))
		return 2, true
	}
	return 0, false
}

func finish(ctx context.Context, err error, stderr io.Writer, interrupted string) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(stderr, "ghaset:", err)
	if ctx.Err() != nil {
		fmt.Fprintln(stderr, interrupted)
		return 130
	}
	return 1
}

func buildVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return version
}
