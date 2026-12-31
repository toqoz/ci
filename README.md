# ci

`ci` runs the checks in `ci.yaml` on your machine and prints which ones passed and how long each took.
A check is a list of steps that run one after another. Checks run in parallel, and you can limit how many of them run at the same time.
For each check that passes, `ci` sets a commit status on `HEAD` so that a pull request shows the result.

It is a single executable that works with any language or framework, because each step is a command.

## What it does not do

- It does not isolate checks. They run directly on your machine, in the same working tree, with your tools and your environment variables.
- It does not run anything on other machines or in the background.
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

Put `ci.yaml` in the root of your repository:

```yaml
groups:
  simulator:
    concurrency: 1
  build:
    concurrency: 2

checks:
  - name: ios
    group: simulator
    steps:
      - name: build
        run: ios/build.sh
      - name: test
        run: ios/test.sh
        timeout: 10m

  - name: server
    group: build
    steps:
      - name: test
        run: ["cargo", "test", "--workspace"]
        cwd: server

  - name: web
    steps:
      - name: test
        run: npm test
        cwd: web
        env:
          CI: "true"

  - name: lint
    signoff: false
    steps:
      - name: fmt
        run: cargo fmt --check
```

`checks` is a list with at least one check. Each check accepts these keys:

| Key | Required | Meaning |
| --- | --- | --- |
| `name` | yes | A name that no other check uses, ignoring case. |
| `steps` | yes | A list with at least one step. |
| `group` | no | The name of an entry in `groups`. See [Limit concurrency](#limit-concurrency). |
| `signoff` | no | `false` keeps `ci` from setting a commit status for this check. The default is `true`. See [Sign off a commit](#sign-off-a-commit). |

Each step accepts these keys:

| Key | Required | Meaning |
| --- | --- | --- |
| `name` | yes | A name that no other step of the same check uses, ignoring case. |
| `run` | yes | A string runs in `/bin/sh -e`. A list of strings runs directly, without a shell. |
| `cwd` | no | The working directory, relative to the config file. The default is the directory of the config file. |
| `env` | no | Variables to add to the environment. The values are strings, so quote numbers and `true`. |
| `timeout` | no | A limit such as `90s` or `1h30m`, or a number of seconds. When a step exceeds it, `ci` stops every process in the step's process group and the step fails. |

Because of `-e`, a script with several lines stops at the first line that fails.
Steps cannot read from the terminal. Their standard input is empty.
When `run` is a list and `env` sets `PATH`, `ci` looks for the program in that `PATH`.

An unknown key, a key without a value, and a value of the wrong type are errors.

### Limit concurrency

All checks run at the same time unless you put them in a group.
`groups` is an optional map from a group name to its settings. The only setting is `concurrency`, which is required: an integer of 1 or more.
Checks with the same `group` never run more than `concurrency` at a time. Groups do not affect each other, and checks without a `group` have no limit.

`ci` starts checks in the order you write them. If the group of a check is full, the check waits and later checks can start before it.
A check occupies its place in the group from its first step to its last.

A check that names an undefined group and a group that no check uses are errors. Group names are case-sensitive.

Checks share the working tree, so checks that run at the same time must not write to the same files. To keep two checks apart, put them in a group with `concurrency: 1`.

### Output

If only one check runs, its output appears while it runs.

If several checks run, `ci` holds back the output of each check and prints it as one block when the check finishes, so the output of two checks never mixes.
The blocks appear in the order in which the checks finish. Each block goes to standard output, including what the steps wrote to standard error.
Meanwhile, a terminal shows one line with the running checks and how long each has been running. If standard output is not a terminal, or if `TERM` is `dumb`, `ci` prints a line when a check starts instead.

## Run

```sh
ci
```

Without `--config`, `ci` reads `ci.yaml` in the root of the git repository, even if you run it in a subdirectory that has its own `ci.yaml`.
If the config file is a symlink, its directory is that of the file it points to.
A failed step does not stop the other steps or checks unless you pass `--fail-fast`.

| Option | Meaning |
| --- | --- |
| `--check NAME` | Run only this check. Repeatable. |
| `--step NAME` | Run only the steps with this name, in every selected check that has one. Repeatable. A run with this option does not sign off. |
| `--fail-fast` | Stop at the first failure. No other step or check starts, and running ones are stopped and count as interrupted. |
| `--list` | List the checks with their groups and steps, and exit. |
| `--config PATH` | Read this file instead. Steps run in its directory, and signoff applies to the repository that contains it. |
| `--signoff` | Require signoff: exit with 1 if a check that passed cannot be signed off. |
| `--no-signoff` | Do not sign off any check. |

`--check` and `--step` match the whole name and ignore case.
If you repeat an option, `ci` runs everything that matches any of its names.
If you pass both options, `ci` runs only the steps that match both. For example, `ci --check ios --step test` runs the step `test` of the check `ios`.
A check name that matches nothing is an error, and so is a step name that matches nothing in the selected checks.

The output ends with a summary:

```
Summary
  failed       ios          48.12s
  passed         build      41.37s
  failed         test        6.75s  exit 1
  passed       web           6.02s
  passed         test        6.02s
Failed: ios / test
1/2 checks passed in 48.12s
```

| Exit code | Meaning |
| --- | --- |
| 0 | Every selected check passed. |
| 1 | A check failed, a signoff that you required did not happen, or a request to set a status failed. |
| 2 | The config or the command line is invalid. |
| 128 + signal | A signal stopped the run. Ctrl-C gives 130. |

Ctrl-C stops the running steps, skips the rest, and prints the summary.
If a step does not exit within 5 seconds, `ci` kills it. A second Ctrl-C kills it immediately.

If the program that reads the output exits, as in `ci | head`, `ci` notices the next time it prints something. If several checks run, it stops the running steps. If only one check runs, it does not start the next step. It then exits with 141.

## Sign off a commit

```sh
git push
ci
```

After all checks have finished, `ci` calls `gh api` once for each check that passed and sets a `success` status on `HEAD`.
The status is named `signoff/<check name>`, for example `signoff/ios`. A check with `signoff: false` gets no status.
A check that fails does not keep the others from being signed off.
`gh` handles authentication and chooses the repository. If you have several remotes, choose one with `gh repo set-default`.

You can sign off some of the checks with `--check`, for example `ci --check ios`.

`ci` prints the reason and does not sign off a check if one of its steps failed. It does not sign off any check if any of these is true:

- You used `--step`.
- A signal stopped the run.
- The working tree had uncommitted or untracked files before the run or at any later check of the working tree. Ignored files do not count.
- `HEAD` pointed to another commit at any time during the run, even if it moved back.
- The reflog of `HEAD` is missing or empty, or it lost entries during the run. `ci` needs it to see a move that is undone while steps run. Git creates this reflog unless `core.logAllRefUpdates` is `false`.
- The GitHub repository does not have the commit. `ci` asks GitHub, in the same repository that receives the status.
- `ci` cannot ask GitHub, for example because `gh` is not installed, the network is down, or you do not have access.

Without `--signoff`, none of these makes `ci` fail unless a step failed. You can still run some of the steps, or run with uncommitted changes, without an error.
With `--signoff`, `ci` exits with 1 if a check that passed could not be signed off. `--signoff` does not override `signoff: false` in the config.
In both cases, `ci` exits with 1 if a request that sets a status fails.

### What signoff does not detect

Do not edit files during a run. `ci` looks at the working tree and `HEAD` when the run starts, whenever a step finishes and no other step is running, after all checks have finished, and immediately before it sets each status.

- **While checks run concurrently, `ci` does not detect a change to files that is started and undone.** For example, one check can edit a file and restore it while another check reads it, and `ci` signs off both.
- If only one check runs, `ci` also looks between its steps. It still does not see an edit that is undone within one step.

The reflog shows a move of `HEAD` that was undone, even while checks run concurrently.

### Require a signoff before merging

1. Sign off one commit so that GitHub knows the status names.
2. In the repository settings, add a branch protection rule for your default branch.
3. Select **Require status checks to pass before merging**.
4. Add `signoff/<check name>` for each check that you want to require.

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

To run every check in this repository's own `ci.yaml`:

```sh
go run .
```

## License

[BSD 3-Clause](LICENSE)

## See also

- [Rails `ActiveSupport::ContinuousIntegration`](https://redirect.github.com/rails/rails/blob/main/activesupport/lib/active_support/continuous_integration.rb): a Ruby DSL for CI steps, which `bin/ci` runs from `config/ci.rb`.
- [gh-signoff](https://redirect.github.com/basecamp/gh-signoff): a GitHub CLI extension that signs off commits with a commit status.
