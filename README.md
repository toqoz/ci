# ci

`ci` runs the steps in `ci.yaml` on your machine and prints which ones passed and how long each took.
Steps run one after another, unless you let a group run several at the same time.
If every step passes, it can set a commit status on `HEAD` so that a pull request shows the result.

It is a single executable that works with any language or framework, because each step is a command.

## What it does not do

- It does not isolate steps. They run directly on your machine, with your tools and your environment variables.
- It does not run groups in parallel, or steps on other machines. Only steps in the same group can run at the same time.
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
  - name: lint
    steps:
      - name: web lint
        run: npm run lint
        cwd: web

  - name: test
    parallel: 2
    steps:
      - name: web tests
        run: npm test
        cwd: web
        env:
          CI: "true"
      - name: server tests
        run: ["cargo", "test", "--workspace"]
        timeout: 10m

signoff:
  enabled: false
  context: signoff
```

`groups` is a list with at least one group. Groups run one after another, in the order you write them.
Each group accepts these keys:

| Key | Required | Meaning |
| --- | --- | --- |
| `name` | yes | A name that no other group uses, ignoring case. |
| `steps` | yes | A list with at least one step. |
| `parallel` | no | How many steps of the group may run at the same time. An integer of 1 or more. The default is 1. |

Each step accepts these keys:

| Key | Required | Meaning |
| --- | --- | --- |
| `name` | yes | A name that no other step in the file uses, ignoring case. |
| `run` | yes | A string runs in `/bin/sh -e`. A list of strings runs directly, without a shell. |
| `cwd` | no | The working directory, relative to the config file. The default is the directory of the config file. |
| `env` | no | Variables to add to the environment. The values are strings, so quote numbers and `true`. |
| `timeout` | no | A limit such as `90s` or `1h30m`, or a number of seconds. When a step exceeds it, `ci` stops every process in the step's process group and the step fails. |

`signoff` is optional. See [Sign off a commit](#sign-off-a-commit).

Because of `-e`, a script with several lines stops at the first line that fails.
Steps cannot read from the terminal. Their standard input is empty.
When `run` is a list and `env` sets `PATH`, `ci` looks for the program in that `PATH`.

An unknown key, a key without a value, and a value of the wrong type are errors.

### Run steps in parallel

In a group with `parallel: 2` or more, `ci` starts the steps in the order you write them and starts the next one when a running step finishes.
The steps share the working tree, so they must not write to the same files.

`ci` holds back the output of each step and prints it as one block when the step finishes, so the output of two steps never mixes.
The blocks appear in the order in which the steps finish. Each block goes to standard output, including what the step wrote to standard error.
Meanwhile, a terminal shows one line with the running steps and how long each has been running. If standard output is not a terminal, or if `TERM` is `dumb`, `ci` prints a line when a step starts instead.

With `parallel: 1`, the output of a step appears while the step runs.

## Run

```sh
ci
```

Without `--config`, `ci` reads `ci.yaml` in the root of the git repository, even if you run it in a subdirectory that has its own `ci.yaml`.
If the config file is a symlink, its directory is that of the file it points to.
A failed step does not stop the run unless you pass `--fail-fast`.

| Option | Meaning |
| --- | --- |
| `--group NAME` | Run the steps in this group. Repeatable. |
| `--step NAME` | Run this step. Repeatable. |
| `--fail-fast` | Stop at the first failure. In a parallel group, this also stops the running steps, which count as interrupted. |
| `--list` | List the steps and exit. |
| `--config PATH` | Read this file instead. Steps run in its directory, and signoff applies to the repository that contains it. |
| `--signoff`, `--no-signoff` | Turn signoff on or off, whatever the config says. |

`--group` and `--step` match the whole name and ignore case.
If you pass both, `ci` runs every step that matches either one.
A name that matches nothing is an error.

The output ends with a summary:

```
Summary
  passed       web lint         1.84s
  failed       web tests        6.02s  exit 1
  passed       server tests    41.37s
Failed: web tests
2/3 passed in 43.21s
```

| Exit code | Meaning |
| --- | --- |
| 0 | Every selected step passed. |
| 1 | A step failed, or a signoff that you asked for did not happen. |
| 2 | The config or the command line is invalid. |
| 128 + signal | A signal stopped the run. Ctrl-C gives 130. |

Ctrl-C stops the running steps, skips the rest, and prints the summary.
If a step does not exit within 5 seconds, `ci` kills it. A second Ctrl-C kills it immediately.

If the program that reads the output exits, as in `ci | head`, `ci` notices the next time it prints something. In a parallel group, it stops the running steps. In a sequential group, it does not start the next step. It then exits with 141.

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
- The working tree had uncommitted or untracked files before the run or at any later check. Ignored files do not count.
- `HEAD` pointed to another commit at any time during the run, even if it moved back.
- The reflog of `HEAD` is missing or empty, or it lost entries during the run. `ci` needs it to see a move that is undone between two checks. Git creates this reflog unless `core.logAllRefUpdates` is `false`.
- The GitHub repository does not have the commit. `ci` asks GitHub, in the same repository that receives the status.
- `ci` cannot ask GitHub, for example because `gh` is not installed, the network is down, or you do not have access.

With `--signoff`, each of these makes `ci` exit with 1.
If only the config enables signoff, a failed step is the only one that does. You can still run some of the steps, or run with uncommitted changes, without an error.
In both cases, `ci` exits with 1 if the request that sets the status fails.

`ci` checks the working tree and `HEAD` immediately before each step starts and after it finishes. For a parallel group, it checks before the first step starts and after all steps finish. It checks once more immediately before it sets the status.
Do not edit files during a run. `ci` does not see an edit that is undone within one step. In a parallel group, the steps overlap, so the same applies to the whole group: `ci` does not see an edit that one step makes and another step undoes.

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

To run every step in this repository's own `ci.yaml`:

```sh
go run .
```

## License

[BSD 3-Clause](LICENSE)

## See also

- [Rails `ActiveSupport::ContinuousIntegration`](https://redirect.github.com/rails/rails/blob/main/activesupport/lib/active_support/continuous_integration.rb): a Ruby DSL for CI steps, which `bin/ci` runs from `config/ci.rb`.
- [gh-signoff](https://redirect.github.com/basecamp/gh-signoff): a GitHub CLI extension that signs off commits with a commit status.
