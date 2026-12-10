package setup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type commandSpec struct {
	args    []string
	dir     string
	env     []string
	capture bool
}

type commandResult struct {
	stdout string
	stderr string
	code   int
}

type remoteRunner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Busy   bool   `json:"busy"`
}

func (e *engine) execute(ctx context.Context, spec commandSpec) (commandResult, error) {
	cmd := exec.CommandContext(ctx, spec.args[0], spec.args[1:]...)
	cmd.Dir = spec.dir
	cmd.Env = spec.env
	if cmd.Env == nil {
		cmd.Env = runnerEnvironment(os.Environ())
	}
	cmd.Stdin = os.Stdin
	var stdout, stderr bytes.Buffer
	if spec.capture {
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
	} else {
		cmd.Stdout, cmd.Stderr = e.stdout, e.stderr
	}
	err := cmd.Run()
	result := commandResult{stdout: stdout.String(), stderr: stderr.String()}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		result.code = exit.ExitCode()
		return result, nil
	}
	return result, err
}

func (e *engine) runCommand(ctx context.Context, spec commandSpec) error {
	if spec.env == nil {
		spec.env = runnerEnvironment(os.Environ())
	}
	result, err := e.command(ctx, spec)
	if err != nil {
		return fmt.Errorf("run %s: %w", spec.args[0], err)
	}
	if result.code != 0 {
		return fmt.Errorf("command failed (%d): %s; inspect the output above and rerun after correcting the problem", result.code, strings.Join(spec.args, " "))
	}
	return nil
}

func runnerEnvironment(source []string) []string {
	env := make([]string, 0, len(source))
	for _, entry := range source {
		name, _, _ := strings.Cut(entry, "=")
		name = strings.ToUpper(name)
		if strings.HasPrefix(name, "GH_") || strings.HasPrefix(name, "GITHUB_") || strings.HasPrefix(name, "OP_") || strings.HasPrefix(name, "ACTIONS_RUNNER_INPUT_") {
			continue
		}
		switch name {
		case "RUNNER_ALLOW_RUNASROOT", "RUNNER_CFG_PAT", "BASH_ENV", "ENV":
			continue
		}
		env = append(env, entry)
	}
	return env
}

func apiEnvironment(source []string) []string {
	env := make([]string, 0, len(source)+2)
	for _, entry := range source {
		name, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(name) {
		case "GH_DEBUG", "GH_PROMPT_DISABLED", "GH_PAGER":
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GH_PROMPT_DISABLED=1", "GH_PAGER=cat")
}

func redactSecrets(text string, source []string) string {
	for _, entry := range source {
		name, value, _ := strings.Cut(entry, "=")
		name = strings.ToUpper(name)
		if value != "" && (strings.HasPrefix(name, "GH_") || strings.HasPrefix(name, "GITHUB_") || strings.HasPrefix(name, "OP_") || strings.HasPrefix(name, "ACTIONS_RUNNER_INPUT_")) {
			text = strings.ReplaceAll(text, value, "[REDACTED]")
		}
	}
	return text
}

func (e *engine) api(ctx context.Context, method, endpoint string, target any) error {
	requestCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	env := apiEnvironment(os.Environ())
	result, err := e.command(requestCtx, commandSpec{
		args: []string{"gh", "api", "--hostname", "github.com", "--method", method,
			"-H", "Accept: application/vnd.github+json", "-H", "X-GitHub-Api-Version: 2026-03-10", endpoint},
		env: env, capture: true,
	})
	if err != nil {
		return fmt.Errorf("GitHub API %s %s: %w", method, endpoint, err)
	}
	if result.code != 0 {
		return fmt.Errorf("GitHub API %s %s failed (%d): %s", method, endpoint, result.code, redactSecrets(strings.TrimSpace(result.stderr), env))
	}
	if target == nil {
		return nil
	}
	if err := json.Unmarshal([]byte(result.stdout), target); err != nil {
		return fmt.Errorf("GitHub API returned invalid JSON for %s", endpoint)
	}
	return nil
}

func (e *engine) ensureService(ctx context.Context, directory string) error {
	serviceFile := filepath.Join(directory, ".service")
	args := []string{"./svc.sh"}
	if e.platform == "linux" {
		args = []string{"sudo", "./svc.sh"}
	}
	exists, err := fileExists(serviceFile)
	if err != nil {
		return err
	}
	if !exists {
		install := append(append([]string{}, args...), "install")
		if e.platform == "linux" {
			username, err := e.username()
			if err != nil {
				return fmt.Errorf("resolve service user: %w", err)
			}
			install = append(install, username)
		}
		if err := e.runCommand(ctx, commandSpec{args: install, dir: directory}); err != nil {
			return fmt.Errorf("install service in %s: %w; if a unit or plist was created without .service, inspect and repair it before retrying", directory, err)
		}
	}
	if err := regularFile(serviceFile); err != nil {
		return fmt.Errorf("service installation did not complete in %s: %w", directory, err)
	}
	data, err := os.ReadFile(serviceFile)
	if err != nil {
		return err
	}
	identifier := strings.TrimSpace(string(data))
	var status commandSpec
	if e.platform == "linux" {
		if !regexp.MustCompile(`^actions\.runner\.[A-Za-z0-9_.-]+\.service$`).MatchString(identifier) {
			return fmt.Errorf("unexpected service identifier in %s", serviceFile)
		}
		if err := regularFile(filepath.Join(e.systemdUnits, identifier)); err != nil {
			return fmt.Errorf("service metadata is stale: %s; restore or reinstall the service explicitly", serviceFile)
		}
		status.args = []string{"systemctl", "is-active", "--quiet", identifier}
	} else {
		if filepath.Dir(identifier) != filepath.Join(e.home, "Library", "LaunchAgents") || filepath.Ext(identifier) != ".plist" {
			return fmt.Errorf("unexpected service plist in %s", serviceFile)
		}
		if err := regularFile(identifier); err != nil {
			return fmt.Errorf("service plist is missing: %s; inspect it before retrying", identifier)
		}
		status.args = []string{"launchctl", "list", strings.TrimSuffix(filepath.Base(identifier), ".plist")}
	}
	status.env = runnerEnvironment(os.Environ())
	status.capture = true
	result, err := e.command(ctx, status)
	if err != nil {
		return fmt.Errorf("check service status: %w", err)
	}
	if result.code == 0 {
		return nil
	}
	return e.runCommand(ctx, commandSpec{args: append(args, "start"), dir: directory})
}

func (e *engine) downloadRunner(ctx context.Context, cfg configuration) (string, error) {
	var release struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
			URL    string `json:"browser_download_url"`
			Size   int64  `json:"size"`
		} `json:"assets"`
	}
	path := "latest"
	if cfg.RunnerVersion != "" {
		path = "tags/v" + strings.TrimPrefix(cfg.RunnerVersion, "v")
	}
	if err := e.api(ctx, "GET", "repos/actions/runner/releases/"+path, &release); err != nil {
		return "", err
	}
	if !strings.HasPrefix(release.Tag, "v") || !versionPattern.MatchString(release.Tag) {
		return "", errors.New("unexpected official runner release tag")
	}
	platform, arch := e.platform, e.arch
	if platform == "darwin" {
		platform = "osx"
	}
	if arch == "amd64" {
		arch = "x64"
	}
	filename := fmt.Sprintf("actions-runner-%s-%s-%s.tar.gz", platform, arch, release.Tag[1:])
	expectedURL := "https://github.com/actions/runner/releases/download/" + release.Tag + "/" + filename
	checksum := ""
	var size int64
	for _, asset := range release.Assets {
		if asset.Name != filename {
			continue
		}
		if !regexp.MustCompile(`^sha256:[0-9a-fA-F]{64}$`).MatchString(asset.Digest) || asset.URL != expectedURL {
			return "", fmt.Errorf("official asset is missing a SHA-256 digest or has an unexpected URL: %s; use a current release", filename)
		}
		checksum = strings.ToLower(strings.TrimPrefix(asset.Digest, "sha256:"))
		size = asset.Size
		break
	}
	if checksum == "" {
		return "", fmt.Errorf("official runner asset is unavailable: %s", filename)
	}
	cache := filepath.Join(cfg.pool, "downloads")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return "", err
	}
	archive := filepath.Join(cache, filename)
	if err := regularFile(archive); err == nil {
		actual, err := hashFile(archive)
		if err != nil {
			return "", err
		}
		if actual == checksum {
			return archive, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	fmt.Fprintf(e.stdout, "Downloading %s and checking SHA-256...\n", filename)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, expectedURL, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("User-Agent", "ghaset")
	response, err := e.client.Do(request)
	if err != nil {
		// URL errors can contain temporary signed download URLs; omit them.
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("runner download failed; check the network and retry")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("runner download failed with HTTP %d", response.StatusCode)
	}
	temporary, err := os.CreateTemp(cache, ".runner-*.part")
	if err != nil {
		return "", err
	}
	defer os.Remove(temporary.Name())
	defer temporary.Close()
	digest := sha256.New()
	const downloadLimit int64 = 2 << 30
	written, err := io.Copy(io.MultiWriter(temporary, digest), io.LimitReader(response.Body, downloadLimit+1))
	if err != nil {
		return "", fmt.Errorf("runner download interrupted: %w", err)
	}
	if written > downloadLimit || (size > 0 && written != size) {
		return "", errors.New("runner download size does not match the release asset")
	}
	if hex.EncodeToString(digest.Sum(nil)) != checksum {
		return "", errors.New("runner archive SHA-256 mismatch; no runner was extracted")
	}
	if err := temporary.Sync(); err != nil {
		return "", err
	}
	if err := temporary.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(temporary.Name(), archive); err != nil {
		return "", err
	}
	return archive, nil
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
