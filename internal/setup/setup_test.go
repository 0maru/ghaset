package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type fakeMachine struct {
	t             *testing.T
	e             *engine
	root          string
	archive       []byte
	checksum      string
	calls         []commandSpec
	runners       map[int64]remoteRunner
	active        map[string]bool
	downloads     int
	failStartOnce bool
	failDelete    bool
	corrupt       bool
	onUninstall   func()
}

func newFakeMachine(t *testing.T, platform string) *fakeMachine {
	t.Helper()
	root := t.TempDir()
	archive := makeArchiveFixture(t, root, []archiveFixtureEntry{
		{name: "config.sh", mode: 0o755, data: "fixture config"},
		{name: "bin/installdependencies.sh", mode: 0o755, data: "fixture dependencies"},
	})
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	checksum, err := hashFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	machine := &fakeMachine{t: t, root: root, archive: data, checksum: checksum, runners: make(map[int64]remoteRunner), active: make(map[string]bool)}
	e := &engine{
		stdout: io.Discard, stderr: io.Discard, home: filepath.Join(root, "home"), hostname: "fixture-host",
		platform: platform, arch: "amd64", systemdState: filepath.Join(root, "systemd-state"), systemdUnits: filepath.Join(root, "units"),
		uid: func() int { return 1000 }, lookupPath: func(program string) (string, error) { return "/fixture/" + program, nil },
		username: func() (string, error) { return "runner", nil }, onlineWait: 50 * time.Millisecond, pollInterval: time.Millisecond,
	}
	for _, directory := range []string{e.home, e.systemdState, e.systemdUnits} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	e.command = machine.command
	e.client = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		machine.downloads++
		if request.Header.Get("Authorization") != "" {
			t.Fatal("download inherited authentication")
		}
		body := data
		if machine.corrupt {
			body = append([]byte{}, data...)
			body[len(body)-1] ^= 0xff
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
	})}
	machine.e = e
	return machine
}

func (m *fakeMachine) options(count int) Options {
	return Options{Org: "example-org", Parallel: count, Root: filepath.Join(m.root, "runners"), NamePrefix: "fixture", Yes: true}
}

func (m *fakeMachine) command(_ context.Context, spec commandSpec) (commandResult, error) {
	spec.args = append([]string{}, spec.args...)
	spec.env = append([]string{}, spec.env...)
	m.calls = append(m.calls, spec)
	if spec.args[0] == "gh" {
		endpoint := spec.args[len(spec.args)-1]
		var payload any
		switch {
		case strings.HasPrefix(endpoint, "repos/actions/runner/releases/"):
			platform := m.e.platform
			if platform == "darwin" {
				platform = "osx"
			}
			name := "actions-runner-" + platform + "-x64-2.338.2.tar.gz"
			payload = map[string]any{"tag_name": "v2.338.2", "assets": []any{map[string]any{"name": name, "digest": "sha256:" + m.checksum,
				"browser_download_url": "https://github.com/actions/runner/releases/download/v2.338.2/" + name, "size": len(m.archive)}}}
		case strings.HasSuffix(endpoint, "/registration-token"):
			if optionValue(spec.args, "--method") != "POST" {
				m.t.Fatal("registration token request is not POST")
			}
			payload = map[string]any{"token": "one-hour-registration"}
		case strings.Contains(endpoint, "?name="):
			parsed, _ := url.Parse(endpoint)
			name := parsed.Query().Get("name")
			matches := []remoteRunner{}
			for _, runner := range m.runners {
				if runner.Name == name {
					matches = append(matches, runner)
				}
			}
			payload = map[string]any{"runners": matches}
		default:
			parts := strings.Split(endpoint, "/")
			id, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
			if err != nil {
				return commandResult{}, fmt.Errorf("unhandled API endpoint: %s", endpoint)
			}
			runner, ok := m.runners[id]
			if !ok {
				return commandResult{code: 1, stderr: "gh: Not Found (HTTP 404)"}, nil
			}
			if optionValue(spec.args, "--method") == "DELETE" {
				if m.failDelete || runner.Busy {
					return commandResult{code: 1, stderr: "gh: Bad request (HTTP 422)"}, nil
				}
				delete(m.runners, id)
				// A successful deletion answers 204 without a body.
				return commandResult{}, nil
			}
			payload = runner
		}
		data, err := json.Marshal(payload)
		return commandResult{stdout: string(data)}, err
	}
	if spec.args[0] == "./config.sh" {
		name, target := optionValue(spec.args, "--name"), optionValue(spec.args, "--url")
		id := int64(len(m.runners) + 1)
		m.runners[id] = remoteRunner{ID: id, Name: name, Status: "offline"}
		data, err := json.Marshal(runnerConfig{ID: id, Name: name, URL: target})
		if err != nil {
			return commandResult{}, err
		}
		// Runner-generated .runner files can start with a UTF-8 BOM.
		if err := os.WriteFile(filepath.Join(spec.dir, ".runner"), append([]byte("\xef\xbb\xbf"), data...), 0o600); err != nil {
			return commandResult{}, err
		}
		for _, filename := range []string{".credentials", "svc.sh"} {
			if err := os.WriteFile(filepath.Join(spec.dir, filename), []byte("fixture"), 0o600); err != nil {
				return commandResult{}, err
			}
		}
		return commandResult{}, nil
	}
	serviceIndex := -1
	for i, arg := range spec.args {
		if arg == "./svc.sh" {
			serviceIndex = i
		}
	}
	if serviceIndex != -1 {
		var saved runnerConfig
		if err := readJSON(filepath.Join(spec.dir, ".runner"), &saved); err != nil {
			return commandResult{}, err
		}
		label := "actions.runner.fixture." + saved.Name
		identifier, servicePath := label+".service", filepath.Join(m.e.systemdUnits, label+".service")
		if m.e.platform == "darwin" {
			identifier = filepath.Join(m.e.home, "Library", "LaunchAgents", label+".plist")
			servicePath = identifier
		}
		switch spec.args[serviceIndex+1] {
		case "install":
			if err := os.MkdirAll(filepath.Dir(servicePath), 0o700); err != nil {
				return commandResult{}, err
			}
			if err := os.WriteFile(servicePath, []byte("fixture service"), 0o600); err != nil {
				return commandResult{}, err
			}
			return commandResult{}, os.WriteFile(filepath.Join(spec.dir, ".service"), []byte(identifier+"\n"), 0o600)
		case "start":
			if m.failStartOnce {
				m.failStartOnce = false
				return commandResult{code: 1}, nil
			}
			key := identifier
			if m.e.platform == "darwin" {
				key = label
			}
			m.active[key] = true
			runner := m.runners[saved.ID]
			runner.Status = "online"
			m.runners[saved.ID] = runner
			return commandResult{}, nil
		case "uninstall":
			// Like the official scripts: only macOS fails without its plist.
			if err := os.Remove(servicePath); err != nil && (m.e.platform == "darwin" || !errors.Is(err, os.ErrNotExist)) {
				return commandResult{code: 1}, nil
			}
			delete(m.active, identifier)
			delete(m.active, label)
			if m.onUninstall != nil {
				m.onUninstall()
			}
			if err := os.Remove(filepath.Join(spec.dir, ".service")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return commandResult{}, err
			}
			return commandResult{}, nil
		}
	}
	if spec.args[0] == "systemctl" || spec.args[0] == "launchctl" {
		if m.active[spec.args[len(spec.args)-1]] {
			return commandResult{}, nil
		}
		return commandResult{code: 3}, nil
	}
	if spec.args[0] == "sudo" && (spec.args[1] == "-v" || spec.args[1] == "./bin/installdependencies.sh") {
		return commandResult{}, nil
	}
	return commandResult{}, fmt.Errorf("unexpected command: %v", spec.args)
}

func optionValue(args []string, option string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == option {
			return args[i+1]
		}
	}
	return ""
}

func (m *fakeMachine) count(argument string) int {
	count := 0
	for _, spec := range m.calls {
		for _, arg := range spec.args {
			if arg == argument {
				count++
				break
			}
		}
	}
	return count
}

func TestPoolInstallRerunAndGrowth(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	opts := machine.options(2)
	opts.Labels, opts.LabelsSet, opts.RunnerGroup = "frontend,build", true, "Builds"
	if err := machine.e.run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if machine.count("./config.sh") != 2 || machine.count("start") != 2 || machine.downloads != 1 {
		t.Fatalf("unexpected initial install: configs=%d starts=%d downloads=%d", machine.count("./config.sh"), machine.count("start"), machine.downloads)
	}
	if err := machine.e.run(context.Background(), machine.options(2)); err != nil {
		t.Fatal(err)
	}
	if machine.count("./config.sh") != 2 || machine.count("start") != 2 || machine.downloads != 1 {
		t.Fatal("rerun registered, restarted, or downloaded existing runners")
	}
	if err := machine.e.run(context.Background(), machine.options(3)); err != nil {
		t.Fatal(err)
	}
	if machine.count("./config.sh") != 3 || machine.count("start") != 3 || machine.downloads != 1 {
		t.Fatal("growth should add only one runner and reuse the verified archive")
	}
	if err := machine.e.run(context.Background(), machine.options(1)); err == nil || !strings.Contains(err.Error(), "reducing capacity") {
		t.Fatalf("reduction was not rejected: %v", err)
	}
	changed := machine.options(3)
	changed.Labels, changed.LabelsSet = "different", true
	if err := machine.e.run(context.Background(), changed); err == nil || !strings.Contains(err.Error(), "settings differ") {
		t.Fatalf("configuration change was not rejected: %v", err)
	}
}

func TestPartialServiceFailureResumesRegistration(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	machine.failStartOnce = true
	opts := machine.options(2)
	if err := machine.e.run(context.Background(), opts); err == nil {
		t.Fatal("expected a service error")
	}
	if len(machine.runners) != 1 {
		t.Fatal("completed registration was not retained")
	}
	if err := machine.e.run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if machine.count("./config.sh") != 2 || machine.count("install") != 2 {
		t.Fatal("retry duplicated an existing runner or service")
	}
}

func TestMacLoadedServiceIsReused(t *testing.T) {
	machine := newFakeMachine(t, "darwin")
	for i := 0; i < 2; i++ {
		if err := machine.e.run(context.Background(), machine.options(1)); err != nil {
			t.Fatal(err)
		}
	}
	if machine.count("sudo") != 0 || machine.count("install") != 1 || machine.count("start") != 1 {
		t.Fatal("macOS service was escalated or reloaded")
	}
}

func TestCredentialIsolationAndRepositoryScope(t *testing.T) {
	secrets := map[string]string{
		"GH_TOKEN": "setup-pat", "GITHUB_TOKEN": "other-pat", "GH_DEBUG": "api",
		"OP_SERVICE_ACCOUNT_TOKEN": "onepassword-secret", "ACTIONS_RUNNER_INPUT_TOKEN": "wrong-token",
		"actions_runner_input_replace": "true", "Actions_Runner_Input_Url": "wrong-url",
	}
	for name, value := range secrets {
		t.Setenv(name, value)
	}
	machine := newFakeMachine(t, "linux")
	opts := machine.options(1)
	opts.Org, opts.Repo = "", "Example-Org/App"
	if err := machine.e.run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	for _, spec := range machine.calls {
		arguments := strings.Join(spec.args, " ")
		if strings.Contains(arguments, "setup-pat") || strings.Contains(arguments, "one-hour-registration") {
			t.Fatal("credentials leaked into command arguments")
		}
		if spec.args[0] == "gh" {
			endpoint := spec.args[len(spec.args)-1]
			if !strings.HasPrefix(endpoint, "repos/actions/runner/releases/") && !strings.HasPrefix(endpoint, "repos/example-org/app/actions/runners") {
				t.Fatalf("wrong repository endpoint: %s", endpoint)
			}
			for _, entry := range spec.env {
				if strings.HasPrefix(entry, "GH_DEBUG=") {
					t.Fatal("GitHub API debug logging was inherited")
				}
			}
			continue
		}
		for _, entry := range spec.env {
			name, value, _ := strings.Cut(entry, "=")
			if spec.args[0] == "./config.sh" && name == "ACTIONS_RUNNER_INPUT_TOKEN" && value == "one-hour-registration" {
				continue
			}
			upper := strings.ToUpper(name)
			if strings.HasPrefix(upper, "GH_") || strings.HasPrefix(upper, "GITHUB_") || strings.HasPrefix(upper, "OP_") || strings.HasPrefix(upper, "ACTIONS_RUNNER_INPUT_") {
				t.Fatalf("setup credential or config override inherited: %s", name)
			}
		}
	}
	if err := filepath.WalkDir(opts.Root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || strings.HasSuffix(path, ".tar.gz") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte("setup-pat")) || bytes.Contains(data, []byte("one-hour-registration")) {
			t.Errorf("credentials saved in %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDryRunHasNoSideEffects(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	machine.e.uid = func() int { return 0 }
	machine.e.command = func(context.Context, commandSpec) (commandResult, error) {
		t.Fatal("dry run executed a subprocess")
		return commandResult{}, nil
	}
	opts := machine.options(4)
	opts.DryRun = true
	if err := machine.e.run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(opts.Root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run created its root: %v", err)
	}
	if machine.downloads != 0 {
		t.Fatal("dry run downloaded an archive")
	}
}

func TestDependencyRepairForExistingRunners(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	opts := machine.options(2)
	if err := machine.e.run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	opts.InstallDeps = true
	if err := machine.e.run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if machine.count("./bin/installdependencies.sh") != 1 || machine.count("./config.sh") != 2 || machine.count("start") != 2 {
		t.Fatal("dependency repair should run once without re-registering or restarting")
	}
}

func TestChecksumMismatchPreventsRegistration(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	machine.corrupt = true
	opts := machine.options(1)
	if err := machine.e.run(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected checksum error: %v", err)
	}
	if machine.count("./config.sh") != 0 || len(machine.runners) != 0 {
		t.Fatal("corrupt archive reached runner registration")
	}
	matches, err := filepath.Glob(filepath.Join(opts.Root, "org", opts.Org, "runner-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("corrupt archive published a runner: %v %v", matches, err)
	}
}

func TestPoolLockRejectsConcurrentSetup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "setup.lock")
	unlock, err := lockPool(path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if second, err := lockPool(path); err == nil {
		second()
		t.Fatal("concurrent lock was accepted")
	}
}

func TestOptionsRejectInvalidTargets(t *testing.T) {
	for _, opts := range []Options{
		{Org: "org", Repo: "org/repo", Parallel: 1}, {Org: "../org", Parallel: 1},
		{Repo: "org/../repo", Parallel: 1}, {Repo: "org/..", Parallel: 1},
		{Repo: "org/repo", Parallel: 1, RunnerGroup: "Builds"}, {Org: "org", Parallel: 0},
		{Org: "org", Parallel: 1, Root: "/path with spaces"},
	} {
		if _, err := prepareOptions(opts, t.TempDir()); err == nil {
			t.Errorf("accepted invalid options: %+v", opts)
		}
	}
}

func TestNewDefaultRootUsesGhaset(t *testing.T) {
	home := t.TempDir()
	cfg, err := prepareOptions(Options{Org: "example-org", Parallel: 1}, home)
	if err != nil {
		t.Fatal(err)
	}
	wantRoot, err := canonicalPath(filepath.Join(home, "ghaset-runners"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Root != wantRoot {
		t.Fatalf("default root = %q; want %q", cfg.Root, wantRoot)
	}
	if _, err := os.Stat(cfg.Root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preparing options changed the filesystem: %v", err)
	}
}

func TestRenamedDefaultRequiresExplicitRootForLegacyPools(t *testing.T) {
	for _, scope := range []string{"org", "repo"} {
		for _, both := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/both-%t", scope, both), func(t *testing.T) {
				machine := newFakeMachine(t, "linux")
				opts := machine.options(2)
				if scope == "repo" {
					opts.Org, opts.Repo = "", "example-org/app"
				}
				opts.Root = filepath.Join(machine.e.home, "ghset-runners")
				if err := machine.e.run(context.Background(), opts); err != nil {
					t.Fatal(err)
				}
				newRoot := filepath.Join(machine.e.home, "ghaset-runners")
				if both {
					current := opts
					current.Root = newRoot
					if err := machine.e.run(context.Background(), current); err != nil {
						t.Fatal(err)
					}
				}
				calls, registrations, downloads := len(machine.calls), machine.count("./config.sh"), machine.downloads
				omitted := opts
				omitted.Root = ""
				err := machine.e.run(context.Background(), omitted)
				if err == nil || !strings.Contains(err.Error(), "--root") {
					t.Fatalf("legacy pool was not reported: %v", err)
				}
				if both && !strings.Contains(err.Error(), "both") {
					t.Fatalf("ambiguous roots were not reported: %v", err)
				}
				if !both && !strings.Contains(err.Error(), opts.Root) {
					t.Fatalf("missing instruction to reuse the legacy root: %v", err)
				}
				if len(machine.calls) != calls || machine.downloads != downloads {
					t.Fatal("default-root guard performed an external operation")
				}
				if !both {
					if _, err := os.Stat(newRoot); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("default-root guard created the new root: %v", err)
					}
				}
				if err := machine.e.run(context.Background(), opts); err != nil {
					t.Fatalf("explicit legacy root could not be reused: %v", err)
				}
				if machine.count("./config.sh") != registrations || machine.downloads != downloads {
					t.Fatal("explicit legacy root duplicated existing registrations")
				}
			})
		}
	}
}

func TestSetupAppliesOnlyAfterConfirmation(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	opts := machine.options(2)
	opts.Yes = false
	for _, answer := range []string{"", "\n", "n\n", "maybe\n"} {
		var out bytes.Buffer
		machine.e.stdin, machine.e.stdout = strings.NewReader(answer), &out
		if err := machine.e.run(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "not confirmed") {
			t.Fatalf("answer %q applied the plan: %v", answer, err)
		}
		if !strings.Contains(out.String(), "register: fixture-") || !strings.Contains(out.String(), "[y/N]") {
			t.Fatalf("plan or prompt was not shown: %s", &out)
		}
	}
	if _, err := os.Stat(opts.Root); !errors.Is(err, os.ErrNotExist) || len(machine.calls) != 0 {
		t.Fatalf("declined plan changed something: %v, %d commands", err, len(machine.calls))
	}

	// Input after the answer belongs to subprocesses such as sudo.
	input := strings.NewReader("Yes\nrest")
	machine.e.stdin = input
	if err := machine.e.run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if rest, _ := io.ReadAll(input); string(rest) != "rest" || machine.count("./config.sh") != 2 {
		t.Fatalf("confirmed plan: unread input %q, %d registrations", rest, machine.count("./config.sh"))
	}
}

func TestInterruptedConfirmationStops(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	opts := machine.options(1)
	opts.Yes = false
	reader, writer := io.Pipe()
	defer writer.Close()
	machine.e.stdin = reader
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := machine.e.run(ctx, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("unanswered prompt did not stop on cancellation: %v", err)
	}
	if len(machine.calls) != 0 {
		t.Fatal("interrupted prompt applied the plan")
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(buffer []byte) (int, error) {
	return f(buffer)
}

func TestConfirmedPlanIsNotAppliedToAChangedPool(t *testing.T) {
	machine := newFakeMachine(t, "linux")
	opts := machine.options(2)
	opts.Yes = false
	answer := strings.NewReader("y\n")
	concurrent := false
	// Another invocation completes while this one waits at the prompt.
	machine.e.stdin = readerFunc(func(buffer []byte) (int, error) {
		if !concurrent {
			concurrent = true
			if err := machine.e.run(context.Background(), machine.options(1)); err != nil {
				t.Error(err)
			}
		}
		return answer.Read(buffer)
	})
	if err := machine.e.run(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "pool changed") {
		t.Fatalf("stale plan was applied: %v", err)
	}
	if machine.count("./config.sh") != 1 {
		t.Fatal("stale plan registered a runner")
	}
}
