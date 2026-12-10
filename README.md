# ghaset

English | [日本語](docs/README.ja.md)

A Go CLI that sets up GitHub Actions self-hosted runners with a target organization or repository and a parallel job count.

```bash
# Register four runners for an organization
ghaset --org example-org --parallel 4

# Register two runners for a repository
ghaset --repo example-org/example-repo --parallel 2

# Remove the organization's runners from this machine
ghaset remove --org example-org
```

Each runner handles one job at a time. `--parallel 4` creates four independent runner configurations, working directories, and services on the same machine. They share the host's CPU, memory, disk, and other resources.

## Installation

Install with Go 1.25 or later:

```bash
go install github.com/0maru/ghaset@latest
```

If your shell cannot find `ghaset`, add the Go installation directory to `PATH`. This is usually `$(go env GOPATH)/bin`, or the directory specified by `GOBIN`.

To build from source:

```bash
git clone https://github.com/0maru/ghaset.git
cd ghaset
go build -o ghaset .
./ghaset --help
```

The compiled binary does not require Go at runtime. Downloads and archive extraction use the Go standard library, so Python, curl, and tar are also unnecessary.

### Upgrading from ghset

Install the new module path above and use the `ghaset` command. Existing runner pools created by `ghset` stay in their original directories. Reuse an existing pool by explicitly selecting its installation root:

```bash
ghaset --org example-org --parallel 4 --root "$HOME/ghset-runners"
```

The new default is `~/ghaset-runners`. When matching state exists under the old default `~/ghset-runners`, ghaset requires an explicit `--root` to prevent accidental duplicate pools. This also applies when both locations contain state. It does not move existing runner directories or service files.

## Supported environments

| Component | Support |
| --- | --- |
| GitHub | GitHub.com |
| Linux | A distribution supported by the official runner, with systemd running |
| macOS | A version supported by the official runner; uses a user LaunchAgent |
| CPU | x64 / ARM64 |
| Runtime dependencies | GitHub CLI `gh`; `sudo` and `systemctl` on Linux, or `launchctl` on macOS |

Run ghaset as a dedicated, non-root runner user. On Linux, ghaset invokes `sudo` for the required service operations. macOS services depend on the user's login session; they are not system services that start before login.

Install job tools such as Node.js, pnpm, Docker, and Xcode separately. Containers without systemd, Windows, and GitHub Enterprise Server are not supported.

## Authentication

### Use GitHub CLI credentials

```bash
gh auth login --hostname github.com

# Add the required scope for organization registration
gh auth refresh --hostname github.com --scopes admin:org
```

The authenticated user needs administrative access to the target, in addition to the appropriate token permissions.

| Target | Fine-grained PAT permission | Classic PAT / OAuth scope |
| --- | --- | --- |
| Organization | Organization permissions → Self-hosted runners: Read and write | `admin:org`; `repo` is also required for private repository contexts |
| Repository | Repository permissions → Administration: Read and write | `repo` |

### Load a token from 1Password

Use `op run` to resolve a token into the command's environment. Replace `op://...` with the reference to your vault, item, and field.

```bash
GH_TOKEN='op://Private/GitHub Runner/token' \
  op run -- ghaset --org example-org --parallel 4
```

When `GH_TOKEN` is supplied, `gh auth login` is unnecessary. ghaset does not save the administrative PAT to disk or pass it to runner configuration and service subprocesses. It requests a short-lived registration token and passes that token to the official runner through the environment, keeping it out of command arguments.

The official runner stores its own connection credentials locally. Jobs run as the runner user and can access that user's files and existing `gh` credentials. ghaset is intended for trusted jobs running under a dedicated user account.

## Setup

Preview the target, runner names, and installation paths first. `--dry-run` does not create files, call APIs, or execute external commands.

```bash
ghaset --org example-org --parallel 4 --dry-run
```

Run the command without `--dry-run` to download the official runner, verify its SHA-256 checksum, register each instance, install and start its service, and check that GitHub reports it as `online`.

```bash
ghaset --org example-org --parallel 4
```

Before changing anything, ghaset prints the plan, marking each runner as `register` (new) or `reuse` (already set up), and asks `Apply this plan? [y/N]`. Any answer other than `y` or `yes` cancels without creating files or registrations. Pass `--yes` to skip the prompt, for example in scripts where no one can answer it.

Use `--labels` during initial setup to assign comma-separated custom labels to every runner in the pool. This example assigns both `frontend` and `build` to all four runners. The `--runner-group` option is optional.

```bash
ghaset \
  --org example-org \
  --parallel 4 \
  --labels frontend,build \
  --runner-group Builds
```

The organization runner group's existing repository access restrictions still apply. ghaset does not create groups or change their access settings.

### Use the runners in a workflow

With the labels above, a job can use `runs-on: [self-hosted, frontend, build]` to select any runner with all three labels.

After setup, ghaset prints a `runs-on` value containing a label unique to this runner pool. Copy the printed value into your job:

```yaml
jobs:
  build:
    # Replace this label with the one printed by ghaset
    runs-on: [self-hosted, gha-xxxxxxxxxx]
    steps:
      - run: echo "Runner is ready"
```

The parallel count controls how many jobs this pool can accept at once. Workflow dependencies, `concurrency`, and a matrix's `max-parallel` settings can impose additional limits.

### Rerun setup or add capacity

Rerunning with the same target and `--root` reuses registered runners and adds only the missing instances. ghaset does not restart services that are already active.

```bash
# Increase capacity from four runners to six
ghaset --org example-org --parallel 6
```

The plan shows the four existing runners as `reuse` and the two new ones as `register`.

Omitted labels, runner group, and name prefix are inherited from the saved configuration. If registration succeeds but service startup fails, resolve the cause and rerun the same command to continue.

Under the same root, setup rejects a smaller `--parallel`, changes to the existing labels, group, or prefix, and replacement of runners with matching names. To reduce capacity, use `ghaset remove --keep N` as described below. A failed official service installation that leaves a unit or plist without complete local metadata requires manual inspection and repair.

### Remove runners

`ghaset remove` reverses setup on the same machine. For each runner, it uninstalls the service, unregisters the runner from GitHub, and deletes the runner directory.

```bash
# Preview which runners would be removed
ghaset remove --org example-org --dry-run

# Remove the whole pool
ghaset remove --org example-org

# Reduce capacity from six runners to four
ghaset remove --org example-org --keep 4
```

`--keep N` leaves the N lowest-numbered runners and removes the rest. The pool's `runs-on` label stays the same, and a later setup run with a larger `--parallel` adds runners again. Without `--keep`, ghaset removes every runner and also deletes the pool's download cache and saved configuration. Use the same target and `--root` as during setup; the required token permissions are also the same.

ghaset lists the runners to remove and asks `Remove these runners? [y/N]`; `--yes` skips the prompt. If one of them is running a job, ghaset stops before changing anything, because stopping the service would kill the job. Wait for the job to finish or cancel it, then rerun. ghaset checks again after the confirmation and right before it stops each service. If a runner accepts a job while others are being removed, ghaset stops there and keeps that runner and the ones after it. If a step fails, resolve the cause and rerun the same command to continue.

ghaset removes only runner directories that it created and GitHub registrations whose IDs match those directories. On macOS, run the command in the login session that runs the services. When files created by jobs cannot be deleted without `sudo`, ghaset reports the directory; delete it manually and rerun.

## Options

| Option | Description |
| --- | --- |
| `--org ORG` | Organization login; mutually exclusive with `--repo` |
| `--repo OWNER/REPO` | Repository; mutually exclusive with `--org` |
| `--parallel N` | Number of runners in this pool; required |
| `--labels LABELS` | Additional labels, separated by commas |
| `--runner-group NAME` | Existing organization runner group |
| `--name-prefix PREFIX` | Runner name prefix; initially defaults to the hostname |
| `--root PATH` | Installation root; defaults to `~/ghaset-runners` |
| `--runner-version VERSION` | Initial version for new runners; defaults to the latest official release |
| `--install-deps` | Run the official Linux OS dependency installer once with `sudo`, including for an existing setup |
| `--dry-run` | Display the local plan only |
| `--yes` | Apply the plan without asking for confirmation |
| `--version` | Display the ghaset version |
| `--help` | Display help |

`ghaset remove` accepts these options:

| Option | Description |
| --- | --- |
| `--org ORG` | Organization login; mutually exclusive with `--repo` |
| `--repo OWNER/REPO` | Repository; mutually exclusive with `--org` |
| `--keep N` | Number of lowest-numbered runners to keep; defaults to `0`, which removes the pool |
| `--root PATH` | Installation root used during setup; defaults to `~/ghaset-runners` |
| `--dry-run` | Display the runners that would be removed, without changes |
| `--yes` | Remove without asking for confirmation |
| `--help` | Display help |

`--runner-version` selects the download used for new instances. Runner automatic updates remain enabled. `--install-deps` changes OS dependency packages; it does not install job tools such as Node.js or pnpm.

Use installation paths without spaces or special characters, as required by the official service templates. The installation root differs from the earlier Python script, and ghaset does not automatically migrate that script's state.

## Development and verification

```bash
go test -race ./...
go vet ./...
go build .
```

CI runs tests, static checks, builds, and dry-run smoke tests on Linux and macOS, covering the minimum supported Go version and the stable release. It also cross-builds for Linux and macOS on amd64 and arm64.

Tests simulate GitHub API and service operations. CI does not register real runners or install services.

## References

- [GitHub: Self-hosted runner REST API](https://docs.github.com/en/rest/actions/self-hosted-runners)
- [GitHub: Configure the runner as a service](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/configure-the-application)
- [GitHub: Self-hosted runner requirements](https://docs.github.com/en/actions/reference/runners/self-hosted-runners)
- [1Password: Load secrets into environment variables](https://developer.1password.com/docs/cli/secrets-environment-variables/)

## License

[MIT](LICENSE)
