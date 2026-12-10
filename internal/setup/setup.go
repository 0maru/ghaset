// Package setup provisions a fixed, persistent pool of GitHub Actions runners.
package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type engine struct {
	stdin        io.Reader
	stdout       io.Writer
	stderr       io.Writer
	home         string
	hostname     string
	platform     string
	arch         string
	systemdState string
	systemdUnits string
	uid          func() int
	lookupPath   func(string) (string, error)
	username     func() (string, error)
	command      func(context.Context, commandSpec) (commandResult, error)
	client       *http.Client
	onlineWait   time.Duration
	pollInterval time.Duration
}

// Run creates or resumes a runner pool. Completed registrations are deliberately
// retained after an error, so rerunning the same command can continue safely.
func Run(ctx context.Context, opts Options, stdout, stderr io.Writer) error {
	e, err := newEngine(stdout, stderr)
	if err != nil {
		return err
	}
	return e.run(ctx, opts)
}

func newEngine(stdout, stderr io.Writer) (*engine, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("find user home: %w", err)
	}
	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("find hostname: %w", err)
	}
	e := &engine{
		stdin: os.Stdin, stdout: stdout, stderr: stderr, home: home, hostname: hostname,
		platform: runtime.GOOS, arch: runtime.GOARCH,
		systemdState: "/run/systemd/system", systemdUnits: "/etc/systemd/system",
		uid: os.Geteuid, lookupPath: exec.LookPath,
		username: func() (string, error) {
			current, err := user.LookupId(strconv.Itoa(os.Geteuid()))
			if err != nil {
				return "", err
			}
			return current.Username, nil
		},
		onlineWait: 60 * time.Second, pollInterval: 3 * time.Second,
		client: &http.Client{
			Timeout: 20 * time.Minute,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if req.URL.Scheme != "https" || len(via) >= 10 {
					return errors.New("runner download must use HTTPS and at most 10 redirects")
				}
				return nil
			},
		},
	}
	e.command = e.execute
	return e, nil
}

func (e *engine) checkPlatform() error {
	if (e.platform != "linux" && e.platform != "darwin") || (e.arch != "amd64" && e.arch != "arm64") {
		return errors.New("supported platforms: Linux with systemd or macOS, x64 or ARM64")
	}
	return nil
}

func (e *engine) run(ctx context.Context, opts Options) error {
	if err := e.checkPlatform(); err != nil {
		return err
	}
	cfg, err := prepareOptions(opts, e.home)
	if err != nil {
		return err
	}
	if e.platform != "linux" && opts.InstallDeps {
		return errors.New("--install-deps is for Linux only")
	}
	if err := e.checkPoolPath(cfg); err != nil {
		return err
	}
	settings, err := e.settings(cfg)
	if err != nil {
		return err
	}
	slots := instances(cfg, settings)
	if err := e.checkInstances(ctx, cfg, slots, false); err != nil {
		return err
	}
	if cfg.DryRun {
		writePlan(e.stdout, cfg, settings, slots)
		fmt.Fprintf(e.stdout, "Workflow: runs-on: [self-hosted, gha-%s]\nDry run: no files, services or GitHub registrations changed.\n", settings.PoolID)
		return nil
	}
	if err := e.preflight(); err != nil {
		return err
	}
	// Ask before the pool directory and lock exist, so declining leaves no files.
	writePlan(e.stdout, cfg, settings, slots)
	if err := e.confirm(ctx, "Apply this plan?", cfg.Yes); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.pool, 0o700); err != nil {
		return err
	}
	unlock, err := lockPool(filepath.Join(cfg.pool, "setup.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	// Another completed invocation may have created state before the lock.
	confirmed, planned := settings, slots
	settings, err = e.settings(cfg)
	if err != nil {
		return err
	}
	slots = instances(cfg, settings)
	if err := e.checkInstances(ctx, cfg, slots, true); err != nil {
		return err
	}
	if !reflect.DeepEqual(settings, confirmed) || !reflect.DeepEqual(slots, planned) {
		return errors.New("the pool changed after the plan was shown; rerun to review the current plan")
	}
	if e.platform == "linux" {
		if err := e.runCommand(ctx, commandSpec{args: []string{"sudo", "-v"}}); err != nil {
			return err
		}
	}
	if err := writeJSON(filepath.Join(cfg.pool, "setup.json"), settings); err != nil {
		return err
	}
	archive := ""
	for _, slot := range slots {
		exists, err := fileExists(slot.dir)
		if err != nil {
			return err
		}
		if !exists {
			archive, err = e.downloadRunner(ctx, cfg)
			if err != nil {
				return err
			}
			break
		}
	}
	dependenciesDone := false
	for index := range slots {
		slot := &slots[index]
		if err := ctx.Err(); err != nil {
			return err
		}
		fmt.Fprintf(e.stdout, "Setting up %s...\n", slot.name)
		exists, err := fileExists(slot.dir)
		if err != nil {
			return err
		}
		if !exists {
			if err := extractRunner(archive, slot.dir, instanceMarker{Name: slot.name, URL: cfg.url}); err != nil {
				return fmt.Errorf("extract %s: %w", slot.name, err)
			}
		}
		if cfg.InstallDeps && !dependenciesDone {
			if err := e.runCommand(ctx, commandSpec{args: []string{"sudo", "./bin/installdependencies.sh"}, dir: slot.dir}); err != nil {
				return err
			}
			dependenciesDone = true
		}
		if slot.id == 0 {
			if err := e.register(ctx, cfg, settings, *slot); err != nil {
				return err
			}
			if err := checkLocalInstance(cfg, slot); err != nil {
				return err
			}
			if slot.id == 0 {
				return fmt.Errorf("registration did not save a runner identity: %s", slot.dir)
			}
		}
		if err := e.ensureService(ctx, slot.dir); err != nil {
			return err
		}
	}
	if err := e.waitOnline(ctx, cfg, slots); err != nil {
		return err
	}
	fmt.Fprintf(e.stdout, "\nReady: %d runners online.\nWorkflow: runs-on: [self-hosted, gha-%s]\n", cfg.Parallel, settings.PoolID)
	fmt.Fprintln(e.stdout, "Each runner handles one job. Host CPU, RAM, disk and network are shared.")
	if e.platform == "darwin" {
		fmt.Fprintln(e.stdout, "macOS services depend on this user's login session (LaunchAgents).")
	}
	return nil
}

// confirm asks before a plan is applied. Anything but an explicit yes,
// including input that ends without an answer, declines.
func (e *engine) confirm(ctx context.Context, question string, assumeYes bool) error {
	if assumeYes {
		return nil
	}
	fmt.Fprintf(e.stdout, "%s [y/N]: ", question)
	answer := make(chan string, 1)
	go func() {
		// Read single bytes so input after the answer stays available to
		// subprocesses, which share this standard input.
		var line []byte
		buffer := make([]byte, 1)
		for e.stdin != nil {
			count, err := e.stdin.Read(buffer)
			if count == 1 && buffer[0] == '\n' {
				break
			}
			line = append(line, buffer[:count]...)
			if err != nil {
				break
			}
		}
		answer <- string(line)
	}()
	select {
	case <-ctx.Done():
		// A blocked terminal read cannot be canceled; the process exits instead.
		fmt.Fprintln(e.stdout)
		return ctx.Err()
	case line := <-answer:
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return nil
		}
		return errors.New("not confirmed, so nothing was changed; answer y, or pass --yes to skip this prompt")
	}
}

func (e *engine) checkPoolPath(cfg configuration) error {
	relative, err := filepath.Rel(cfg.Root, cfg.pool)
	if err != nil {
		return err
	}
	path := cfg.Root
	for _, part := range strings.Split(relative, string(filepath.Separator)) {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("pool path must contain real directories, not symlinks: %s", path)
		}
	}
	return nil
}

func (e *engine) preflight() error {
	if e.uid() == 0 {
		return errors.New("run ghaset as a non-root runner user; Linux service commands invoke sudo when needed")
	}
	programs := []string{"gh"}
	if e.platform == "linux" {
		programs = append(programs, "sudo", "systemctl")
		info, err := os.Stat(e.systemdState)
		if err != nil || !info.IsDir() {
			return errors.New("Linux requires a running systemd instance; containers without systemd are unsupported")
		}
	} else {
		programs = append(programs, "launchctl")
		if !pathPattern.MatchString(e.home) {
			return errors.New("macOS user home must not contain spaces or special characters (official service template limitation)")
		}
	}
	for _, program := range programs {
		if _, err := e.lookupPath(program); err != nil {
			return fmt.Errorf("required command is missing: %s", program)
		}
	}
	return nil
}

func (e *engine) checkInstances(ctx context.Context, cfg configuration, slots []instance, remote bool) error {
	for index := range slots {
		slot := &slots[index]
		if err := checkLocalInstance(cfg, slot); err != nil {
			return err
		}
		if !remote {
			continue
		}
		if slot.id != 0 {
			var runner remoteRunner
			if err := e.api(ctx, "GET", fmt.Sprintf("%s/%d", cfg.endpoint, slot.id), &runner); err != nil {
				return err
			}
			if runner.ID != slot.id || runner.Name != slot.name {
				return fmt.Errorf("GitHub runner identity differs: %s", slot.name)
			}
			continue
		}
		var result struct {
			Runners []remoteRunner `json:"runners"`
		}
		if err := e.api(ctx, "GET", cfg.endpoint+"?name="+url.QueryEscape(slot.name)+"&per_page=100", &result); err != nil {
			return err
		}
		for _, runner := range result.Runners {
			if strings.EqualFold(runner.Name, slot.name) {
				return fmt.Errorf("GitHub already has %s but no matching local registration; resolve it or choose another --name-prefix/--root", slot.name)
			}
		}
	}
	return nil
}

func checkLocalInstance(cfg configuration, slot *instance) error {
	exists, err := identifyInstance(cfg, slot)
	if err != nil || !exists {
		return err
	}
	if slot.id == 0 {
		return regularFile(filepath.Join(slot.dir, "config.sh"))
	}
	for _, filename := range []string{".credentials", "svc.sh"} {
		if err := regularFile(filepath.Join(slot.dir, filename)); err != nil {
			return fmt.Errorf("runner registration is incomplete: %s; inspect it before retrying: %w", slot.dir, err)
		}
	}
	return nil
}

// identifyInstance confirms that an existing directory was created for this
// slot and loads its runner ID; the ID stays zero until registration completes.
func identifyInstance(cfg configuration, slot *instance) (bool, error) {
	slot.id = 0
	info, err := os.Lstat(slot.dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return true, fmt.Errorf("runner directory must be a real directory: %s", slot.dir)
	}
	var marker instanceMarker
	if err := readJSON(filepath.Join(slot.dir, "setup-instance.json"), &marker); err != nil {
		return true, fmt.Errorf("directory is not owned by this setup: %s: %w", slot.dir, err)
	}
	if marker != (instanceMarker{Name: slot.name, URL: cfg.url}) {
		return true, fmt.Errorf("directory identity differs: %s", slot.dir)
	}
	var saved runnerConfig
	if err := readJSON(filepath.Join(slot.dir, ".runner"), &saved); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return true, err
	}
	if saved.ID <= 0 || saved.Name != slot.name || strings.ToLower(strings.TrimRight(saved.URL, "/")) != cfg.url {
		return true, fmt.Errorf("existing runner identity differs: %s", slot.dir)
	}
	slot.id = saved.ID
	return true, nil
}

func (e *engine) register(ctx context.Context, cfg configuration, settings poolSettings, slot instance) error {
	var registration struct {
		Token string `json:"token"`
	}
	if err := e.api(ctx, "POST", cfg.endpoint+"/registration-token", &registration); err != nil {
		return err
	}
	if strings.TrimSpace(registration.Token) == "" || strings.ContainsAny(registration.Token, "\x00\r\n") {
		return errors.New("GitHub returned an invalid runner registration token")
	}
	args := []string{"./config.sh", "--unattended", "--url", cfg.url, "--name", slot.name, "--work", "_work",
		"--labels", strings.Join(append([]string{"gha-" + settings.PoolID}, settings.Labels...), ",")}
	if settings.Group != "" {
		args = append(args, "--runnergroup", settings.Group)
	}
	env := append(runnerEnvironment(os.Environ()), "ACTIONS_RUNNER_INPUT_TOKEN="+registration.Token)
	return e.runCommand(ctx, commandSpec{args: args, dir: slot.dir, env: env})
}

func (e *engine) waitOnline(ctx context.Context, cfg configuration, slots []instance) error {
	waitCtx, cancel := context.WithTimeout(ctx, e.onlineWait)
	defer cancel()
	pending := append([]instance{}, slots...)
	fmt.Fprintf(e.stdout, "Waiting up to %s for GitHub to report runners online...\n", e.onlineWait)
	for len(pending) != 0 {
		next := make([]instance, 0, len(pending))
		for _, slot := range pending {
			var runner remoteRunner
			err := e.api(waitCtx, "GET", fmt.Sprintf("%s/%d", cfg.endpoint, slot.id), &runner)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if waitCtx.Err() != nil {
					return offlineError(pending)
				}
				return err
			}
			if runner.ID != slot.id || runner.Name != slot.name {
				return fmt.Errorf("GitHub runner identity differs: %s", slot.name)
			}
			if runner.Status == "online" {
				fmt.Fprintf(e.stdout, "  online: %s\n", slot.name)
			} else {
				next = append(next, slot)
			}
		}
		pending = next
		if len(pending) == 0 {
			return nil
		}
		timer := time.NewTimer(e.pollInterval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return offlineError(pending)
		case <-timer.C:
		}
	}
	return nil
}

func offlineError(pending []instance) error {
	names := make([]string, 0, len(pending))
	for _, slot := range pending {
		names = append(names, slot.name)
	}
	return fmt.Errorf("still offline: %s; inspect svc.sh status and _diag logs, then rerun", strings.Join(names, ", "))
}
