# ci

`ci` runs the steps in `ci.toml` on your machine, one after another, and prints which ones passed and how long each took.
If every step passes, it can set a commit status on `HEAD` so that a pull request shows the result.

It follows two existing tools: `bin/ci` in Rails 8.1, and [gh-signoff](https://redirect.github.com/basecamp/gh-signoff).
Unlike `bin/ci`, it reads a TOML file and does not depend on a language or framework.

## What it does not do

- It does not read GitHub Actions workflows or emulate a runner.
- It does not isolate steps. They run directly on your machine, with your tools and your environment variables.
- It does not run steps in parallel.
- It does not set `CI` or any other environment variable. If a step needs one, set it in `env`.

## Install

`ci` runs on macOS and Linux and needs `git`.

With Go 1.25 or later:

```sh
go install github.com/toqoz/ci@latest
```

With Nix, install it or run it once:

```sh
nix profile install github:toqoz/ci
nix run github:toqoz/ci
```

To use it in another flake, add `github:toqoz/ci` as an input and take `packages.<system>.default`.

To build it from a clone instead, run `go build` in the clone. This creates an executable named `ci`.

Signoff also needs an authenticated [GitHub CLI](https://cli.github.com/).

## Configure

Put `ci.toml` in the root of your repository:

```toml
[[step]]
name = "Lint"
group = "web"
run = "npm run lint"
cwd = "web"

[[step]]
name = "Web tests"
group = "web"
run = "npm test"
cwd = "web"
env = { CI = "true" }

[[step]]
name = "Server tests"
run = ["cargo", "test", "--workspace"]
timeout = 600

[signoff]
enabled = false
context = "signoff"
```

Each `[[step]]` accepts these keys:

| Key | Required | Meaning |
| --- | --- | --- |
| `name` | yes | A name that no other step uses, ignoring case. |
| `run` | yes | A string runs in `/bin/sh -e`. An array runs directly, without a shell. |
| `group` | no | A name shared by steps that you want to select together. |
| `cwd` | no | The working directory, relative to the config file. The default is the directory of the config file. |
| `env` | no | Variables to add to the environment. |
| `timeout` | no | A limit in seconds. When a step exceeds it, `ci` stops every process in the step's process group and the step fails. |

Because of `-e`, a script with several lines stops at the first line that fails.
Steps cannot read from the terminal. Their standard input is empty.
When `run` is an array and `env` sets `PATH`, `ci` looks for the program in that `PATH`.

An unknown key is an error.

## Run

```sh
ci
```

Without `--config`, `ci` reads `ci.toml` in the root of the git repository, even if you run it in a subdirectory that has its own `ci.toml`.
If the config file is a symlink, its directory is that of the file it points to.
A failed step does not stop the run unless you pass `--fail-fast`.

| Option | Meaning |
| --- | --- |
| `--group NAME` | Run the steps in this group. Repeatable. |
| `--step NAME` | Run this step. Repeatable. |
| `--fail-fast` | Stop at the first failure. |
| `--list` | List the steps and exit. |
| `--config PATH` | Read this file instead. Steps run in its directory, and signoff applies to the repository that contains it. |
| `--signoff`, `--no-signoff` | Turn signoff on or off, whatever the config says. |

`--group` and `--step` match the whole name and ignore case.
If you pass both, `ci` runs every step that matches either one.
A name that matches nothing is an error.

The output ends with a summary:

```
Summary
  passed       Lint             1.84s
  failed       Web tests        6.02s  exit 1
  passed       Server tests    41.37s
Failed: Web tests
2/3 passed in 49.23s
```

| Exit code | Meaning |
| --- | --- |
| 0 | Every selected step passed. |
| 1 | A step failed, or a signoff that you asked for did not happen. |
| 2 | The config or the command line is invalid. |
| 128 + signal | A signal stopped the run. Ctrl-C gives 130. |

Ctrl-C stops the current step, skips the rest, and prints the summary.
If the step does not exit within 5 seconds, `ci` kills it. A second Ctrl-C kills it immediately.

## Sign off a commit

```sh
git push
ci --signoff
```

If every step passes, `ci` calls `gh api` to set a `success` status on `HEAD`.
The status is named `signoff` unless you change `context`.
`gh` handles authentication and chooses the repository. If you have several remotes, choose one with `gh repo set-default`.

`ci` prints the reason and does not sign off if any of these is true:

- A step failed.
- You selected only some of the steps.
- The working tree had uncommitted or untracked files before the run or after any step. Ignored files do not count.
- `HEAD` pointed to another commit at any time during the run, even if it moved back.
- The reflog of `HEAD` is missing or empty, or it lost entries during the run. `ci` needs it to see a move that is undone within one step. Git creates this reflog unless `core.logAllRefUpdates` is `false`.
- The GitHub repository does not have the commit. `ci` asks GitHub, in the same repository that receives the status.
- `ci` cannot ask GitHub, for example because `gh` is not installed, the network is down, or you do not have access.

With `--signoff`, each of these makes `ci` exit with 1.
If only the config enables signoff, a failed step is the only one that does. You can still run some of the steps, or run with uncommitted changes, without an error.
In both cases, `ci` exits with 1 if the request that sets the status fails.

Do not edit files during a run. `ci` checks them between steps, so it does not see an edit that you undo before the step ends.

### Require a signoff before merging

1. Sign off one commit so that GitHub knows the status name.
2. In the repository settings, add a branch protection rule for your default branch.
3. Select **Require status checks to pass before merging**.
4. Add `signoff`, or the `context` you configured.

A status belongs to one commit, so each new push needs a new signoff.
Anyone with write access to the repository can set the status by hand. It records that someone vouches for the commit and does not prove that the steps ran.

## Develop

Run the tests:

```sh
go test ./...
```

The assertions come from [gopwt](https://github.com/toqoz/gopwt), a dependency in `go.mod`.
To also see the values inside a failed assertion, run `go tool gopwt test ./...`. You do not have to install anything.

`nix develop` opens a shell with Go.

After you change `go.mod` or `go.sum`, update `vendorHash` in `flake.nix`:

1. Set `vendorHash` to `""`.
2. Run `nix build`. It fails and prints the correct hash after `got:`.
3. Set `vendorHash` to that hash, and run `nix build` again.

To run every step in this repository's own `ci.toml`:

```sh
go run .
```

## License

[BSD 3-Clause](LICENSE)
