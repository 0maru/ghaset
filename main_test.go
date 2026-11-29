package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/0maru/ghaset/internal/setup"
)

func TestInformationalFlagsDoNotRunSetup(t *testing.T) {
	for _, args := range [][]string{nil, {"--help"}, {"-h"}, {"--version"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := runCLI(context.Background(), args, &out, &errOut, func(context.Context, setup.Options, io.Writer, io.Writer) error {
				t.Fatal("informational command must not start setup")
				return nil
			})
			if code != 0 || out.Len() == 0 || errOut.Len() != 0 {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
			}
		})
	}
}

func TestCLIForwardsSettingsAndExplicitEmptyLabels(t *testing.T) {
	var got setup.Options
	var out, errOut bytes.Buffer
	code := runCLI(context.Background(), []string{
		"--repo", "example-org/app", "--parallel", "4", "--labels=", "--dry-run",
		"--root", "/srv/ghaset", "--runner-version", "2.338.2", "--name-prefix", "builder",
	}, &out, &errOut, func(_ context.Context, opts setup.Options, _, _ io.Writer) error {
		got = opts
		return nil
	})
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, &errOut)
	}
	if got.Repo != "example-org/app" || got.Parallel != 4 || !got.DryRun || !got.LabelsSet || got.Labels != "" || got.Root != "/srv/ghaset" || got.RunnerVersion != "2.338.2" || got.NamePrefix != "builder" {
		t.Fatalf("unexpected options: %+v", got)
	}
}

func TestOmittedLabelsCanBeInherited(t *testing.T) {
	code := runCLI(context.Background(), []string{"--org", "example-org", "--parallel", "2"}, io.Discard, io.Discard,
		func(_ context.Context, opts setup.Options, _, _ io.Writer) error {
			if opts.LabelsSet {
				t.Fatal("omitted labels must not clear the persisted configuration")
			}
			return nil
		})
	if code != 0 {
		t.Fatalf("exit code = %d", code)
	}
}

func TestInvalidArgumentsDoNotRunSetup(t *testing.T) {
	for _, args := range [][]string{{"--unknown"}, {"--parallel", "invalid"}, {"unexpected"}} {
		var errOut bytes.Buffer
		code := runCLI(context.Background(), args, io.Discard, &errOut, func(context.Context, setup.Options, io.Writer, io.Writer) error {
			t.Fatal("invalid arguments must not start setup")
			return nil
		})
		if code != 2 || errOut.Len() == 0 {
			t.Fatalf("args=%v code=%d stderr=%q", args, code, &errOut)
		}
	}
}

func TestFailureAndCancellationExitCodes(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		if canceled {
			cancel()
		}
		var errOut bytes.Buffer
		code := runCLI(ctx, []string{"--org", "example-org", "--parallel", "2"}, io.Discard, &errOut,
			func(context.Context, setup.Options, io.Writer, io.Writer) error { return errors.New("setup failed") })
		cancel()
		want := 1
		if canceled {
			want = 130
		}
		if code != want || !strings.Contains(errOut.String(), "setup failed") {
			t.Fatalf("canceled=%v code=%d stderr=%s", canceled, code, &errOut)
		}
	}
}
