# ci

`ci` runs the checks in `ci.yaml` on your machine and reports which ones passed and how long each took.
It puts the current commit in a queue and returns at once. The machine has one queue for all repositories and working trees, and runs one commit at a time.
A check is a list of steps that run one after another. The checks of a run execute in parallel, and you can limit how many of them run at the same time.
For each check, `ci` sets a commit status so that a pull request shows whether it passed.

It is a single executable that works with any language or framework, because each step is a command.

## What it does not do

- It does not isolate checks. They run directly on your machine, with your tools and your environment variables. The checks of a run share one working tree.
- It does not run uncommitted changes. It runs a commit, in a working tree of its own.
- It does not copy ignored files, such as `.env` or `node_modules`, from your working tree, and it does not install dependencies. See [Ignored files](#ignored-files).
- It does not run anything on other machines, or anything that is not in the queue. The queue has no priorities.
- It does not set `CI` or any other environment variable, except for the slots of [pools](#pools). If a step needs one, set it in `env`.

## Install

`ci` runs on macOS and Linux and needs `git` 2.33 or later.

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
pools:
  simulator:
    slots: [my-iphone]
  build:
    slots: 2

checks:
  - name: ios
    use: simulator
    steps:
      - name: build
        run: ios/build.sh
      - name: test
        run: ios/test.sh "$CI_SLOT_SIMULATOR"
        timeout: 10m

  - name: server
    use: build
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
| `use` | no | The name of an entry in `pools`, or a list of names. See [Pools](#pools). |
| `signoff` | no | `false` keeps `ci` from setting a commit status for this check. The default is `true`. See [Sign off a commit](#sign-off-a-commit). |

Each step accepts these keys:

| Key | Required | Meaning |
| --- | --- | --- |
| `name` | yes | A name that no other step of the same check uses, ignoring case. |
| `run` | yes | A string runs in `/bin/sh -e`. A list of strings runs directly, without a shell. |
| `cwd` | no | The working directory, relative to the config file in the working tree of the run. The default is the directory of the config file. |
| `env` | no | Variables to add to the environment. The values are strings, so quote numbers and `true`. |
| `timeout` | no | A limit such as `90s` or `1h30m`, or a number of seconds. When a step exceeds it, `ci` stops every process in the step's process group and the step fails. |

Because of `-e`, a script with several lines stops at the first line that fails.
Steps cannot read from the terminal. Their standard input is empty.
When `run` is a list and `env` sets `PATH`, `ci` looks for the program in that `PATH`.

An unknown key, a key without a value, and a value of the wrong type are errors.

### Pools

All checks of a run execute at the same time unless they have to share something. A pool is something that only a limited number of checks can use at once, such as a device, or the processors during a build.
`pools` is an optional map from the name of a pool to its settings. The only setting is `slots`, which is required:

| `slots` | Meaning |
| --- | --- |
| An integer of 1 or more | This many checks can use the pool at the same time. |
| A list of names | The same, but each slot is a different thing, and a check has to know which one it has. |

`ci` only hands out the names. It does not create or look at what they stand for.

A check with `use` takes one slot of each pool that it names, before its first step, and returns them after its last. It takes all of them at once and never waits while it holds one, so checks cannot block each other. Checks without `use` have no limit.
`ci` starts checks in the order you write them. If a pool of a check has no free slot, the check waits and later checks can start before it. If several slots are free, the check gets the first one.

The steps get the slot in a variable with the name of the pool in upper case and `_` for `-`. For example, the steps of `ios` above have `CI_SLOT_SIMULATOR=my-iphone`, and those of `server` have `CI_SLOT_BUILD=1` or `CI_SLOT_BUILD=2`. `run.json` has the slots of each check as well.
The variable replaces one with the same name from your shell. `env` of a step can override it, and then the step sees that value instead of the slot of the check.

The name of a pool can have `a-z`, `0-9`, `-`, and `_`, and the name of a slot letters, digits, `.`, `-`, and `_`. A slot can only be in one pool. A check that names an undefined pool and a pool that no check uses are errors.
Runs execute one at a time, so a slot is never used by two runs, even if two repositories use the same name.

Pools replace the groups of earlier versions. The old keys are errors, so change them in `ci.yaml`:

| Before | Now |
| --- | --- |
| `groups:` | `pools:` |
| `concurrency: 2` in a group | `slots: 2` in the pool |
| `group: build` in a check | `use: build` |

The name of a group could have any characters. If yours has others than those above, rename it.

Checks share the working tree, so checks that run at the same time must not write to the same files. To keep two checks apart, put them in a pool with `slots: 1`.

## Run

```sh
ci
```

`ci` queues the checks for the commit that `HEAD` points to, prints one line with the ID of the run, and exits:

```
run 1 queued
```

You can then edit files, switch branches, or close the terminal.
It refuses if the working tree has uncommitted or untracked changes, because the run would not contain them. Ignored files do not count.

To wait for the result:

```sh
ci wait 1
```

In a script:

```sh
id=$(ci | cut -d' ' -f2) && ci wait "$id"
```

The line always has this form, whether standard output is a terminal or not, and the ID is always the second word.
If `ci` cannot queue the run, the ID is empty, and `ci wait` exits with 2.

| Command | Meaning |
| --- | --- |
| `ci [options]` | Queue a run and print `run ID queued`. |
| `ci wait ID` | Wait until the run finishes, print the summary, and exit with the exit code of the run. |
| `ci logs ID [--check NAME] [-f]` | Print the output of all checks, or of one. With `-f`, follow it until the checks finish. |
| `ci list` | List the queued and running runs and the 20 that finished last, in the order in which they were queued. |
| `ci cancel ID` | Remove a run from the queue, or stop it if it is running. |
| `ci daemon start` | Start the daemon. Other commands do this on demand. See [The daemon](#the-daemon). |
| `ci daemon stop [--force]` | Stop the daemon. |
| `ci daemon restart [--force]` | Start the daemon again, with this version of `ci` and in this environment. |

`ci wait`, `ci logs`, and `ci cancel` always need the ID. Several working trees and shells can queue runs at the same time, so `ci` does not guess which one you mean. `ci list` shows the IDs.

Without `--config`, `ci` reads `ci.yaml` in the root of the git repository, even if you run it in a subdirectory that has its own `ci.yaml`.
It reads the file from the commit and reports errors before it queues the run.
If the config file is a symlink, its directory is that of the file it points to. A symlink that leads to another repository is an error.
A failed step does not stop the other steps or checks unless you pass `--fail-fast`.

| Option | Meaning |
| --- | --- |
| `--check NAME` | Run only this check. Repeatable. |
| `--step NAME` | Run only the steps with this name, in every selected check that has one. Repeatable. A run with this option does not sign off. |
| `--fail-fast` | Stop at the first failure. No other step or check starts, and running ones are stopped and count as interrupted. |
| `--list` | List the checks in the config file with their pools and steps, and exit. This reads the file in your working tree. |
| `--config PATH` | Read this file instead. `ci` queues the repository that contains it, and steps run in its directory. |
| `--signoff` | Require signoff: the run fails with 1 if a check that passed cannot be signed off. |
| `--no-signoff` | Do not set any commit status. |

`--check` and `--step` match the whole name and ignore case.
If you repeat an option, `ci` runs everything that matches any of its names.
If you pass both options, `ci` runs only the steps that match both. For example, `ci --check ios --step test` runs the step `test` of the check `ios`.
A check name that matches nothing is an error, and so is a step name that matches nothing in the selected checks.

`ci wait` prints a summary:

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

These are the exit codes of a run. `ci wait` exits with them:

| Exit code | Meaning |
| --- | --- |
| 0 | Every selected check passed. |
| 1 | A check failed, the run could not start, a signoff that you required did not happen, or a request to set a status failed. |
| 128 + signal | The run was interrupted. `ci cancel` gives 143. |

`ci` itself exits with 0 when the run is in the queue. This is also the case if it warns that the run could be lost in a power failure, so do not queue it again. Every command exits with 2 if the config, the command line, or the ID is invalid.

Ctrl-C stops `ci wait` and `ci logs`, but not the run. To stop the run, use `ci cancel`.
It sends `SIGTERM` to the running steps, kills those that do not exit within 5 seconds, and skips the rest. A canceled run sets no commit status.
Once `ci` has started to set commit statuses, it is too late: `ci cancel` exits with 1, and the run ends normally.

### How the queue works

Runs execute one at a time, in the order in which you queued them.
The queue belongs to your user account, so another user of the machine has another one.
A daemon runs the queue. There is nothing to set up: if it is not there, any `ci` command that uses the queue starts it, and it stays in the background, using almost no CPU time.

Each step runs in its own process group. Processes that the steps leave in the background are stopped when the run ends: `ci` sends `SIGTERM`, and `SIGKILL` after 5 seconds.
This does not reach a process that has moved to another process group, such as a daemon that a step starts. `ci` does not isolate checks, so a step has to stop such a process itself.

The first process of each group is a small shell named `ci-guard`. `ci` uses it to recognize the group. If something else has killed the guard, `ci` cannot be sure that the processes are those of the step, so it does not stop them. Runs then fail with a message that names the process group until you have stopped it.

A run has the environment variables of the shell in which you queued it, except those that tell git which repository to use, such as `GIT_DIR`.
Until the run finishes, `ci` keeps them in a file that only you can read.

A run also has the umask and the soft resource limits (`ulimit -S`) of that shell. The daemon applies them to each program of the run, and to `git` and `gh`.
It cannot exceed its own hard limits. If a soft limit is higher than that, the run has the hard limit of the daemon instead, and `ci wait` prints which one. This does not make the run fail.

### Where a run executes

**A run executes in the environment of the daemon, not in that of the shell that queued it.** Apart from the variables, the umask, and the soft limits above, everything that a process inherits comes from the process that started the daemon. This includes a sandbox, hard limits, and access to a keychain or a login session.

- If the first `ci` command runs in a sandbox, the daemon and all later runs are in that sandbox too, whoever queues them.
- If the daemon runs outside a sandbox, a run that you queue from inside executes outside. `ci` does not isolate runs, so **do not rely on a sandbox around `ci` to restrict the steps**. To prevent this, deny access to the state directory in the sandbox.

To choose the environment, run `ci daemon restart` in a shell that has it. A daemon that another one starts, for example for a new version of `ci`, keeps the environment of the old one.

### The daemon

You do not have to start the daemon, but you can control it:

- `ci daemon start` starts it in the background and returns. If it is already running, even with another version of `ci`, this does nothing.
- `ci daemon stop` stops it. If a run is active or in the queue, `ci` refuses and exits with 1. With `--force`, it stops the current run as `ci cancel` does, and the other runs stay in the queue. Every `ci wait` and `ci logs ID -f` ends with 1, unless its run has finished. The next `ci` command that uses the queue starts the daemon again and continues.
- `ci daemon restart` stops it in the same way, with the same `--force`, and then starts this version of `ci` in this environment. The queue continues at once, and a `ci wait` goes on. If the daemon is not running, this starts it.

The daemon keeps nothing only in memory, so it can also stop at any other time:

- **It is killed, or the machine restarts.** The current run counts as interrupted, unless `ci` was already setting its [commit statuses](#sign-off-a-commit). The next `ci` command starts another daemon, which first stops what is left of that run, including steps and requests to GitHub, and then continues with the queue. A `ci wait` or `ci logs ID -f` that is still running does this at once and goes on. If there is none, nothing happens until you run `ci` again, because nothing else watches the daemon.
- **It receives `SIGTERM`.** It stops the current run and exits. If there are runs in the queue, another daemon starts and continues with them.
- **You run another version of `ci`.** That version replaces the daemon. If a run is active, the old daemon finishes it first and answers meanwhile. `ci` compares the path, the size, and the modification time of the program file, so a new build also counts as another version.
- **You run a version that cannot talk to the daemon,** because their protocols differ. It replaces the daemon only if no run is active or in the queue, because it might not understand the `ci.yaml` of those runs. Until then, its commands exit with 1, and so does `ci daemon restart --force`. Use the version of the daemon meanwhile, or try again later. The command also exits with 1 if its version cannot start as the daemon, for example because its program file has just been replaced. In both cases, the runs continue.

These rules protect the queue only while a daemon is running. If there is none, the next command starts its own version, which then also executes the runs that another version has queued. Before you update `ci`, let the queue finish.

The daemon also exits if you delete the state directory.

### Where files are

Everything is in `$XDG_STATE_HOME/ci`. The default is `~/.local/state/ci`, on macOS as well as on Linux.

| Path | Content |
| --- | --- |
| `runs/<ID>/<check>.log` | The output of one check, written while it runs. `<check>` is the name of the check, shortened to 100 characters. Characters other than ASCII letters, digits, `.`, `_`, and `-` become `-`, and so does a `.` at the start. If another check of the run already has the file name, ignoring case, `-2`, `-3`, and so on follows. `run.json` has the file name of each check. |
| `runs/<ID>/run.json` | The state and the result of the run: the exit code, and the status and duration of each check and step. |
| `worktrees/<repository>-<hash>/` | The working tree in which `ci` runs the commits of one repository. |
| `daemon.sock` | The socket on which the daemon answers the `ci` commands. |
| `daemon.lock` | The process ID of the daemon, which keeps the file locked. |
| `start.lock` | Locked while a daemon starts. |
| `ci-launch` | A copy of the program of the daemon. It applies the umask and the limits, and then becomes the program of the step. It stays usable if you update `ci` during a run. |
| `daemon.log` | Problems that the daemon could not store in a run. |

`ci` keeps the 50 runs that finished last and deletes older ones. It does not delete a run while `ci wait` or `ci logs` uses it.

Each repository has one such working tree, which `ci` creates with `git worktree add`. It appears in `git worktree list`. `ci` locks it with a random reason, by which it recognizes the working tree later.
Before each run, `ci` checks out the commit there, without git hooks, and deletes untracked files.
`ci` never changes files in your own working tree. If something else is at the path of the managed one, such as a symlink or a working tree that you created, the run fails and `ci` leaves it alone.
The managed working tree can contain another repository or working tree, for example because a step created it. If `ci` would have to delete or overwrite it, the run fails and names it, and so do later runs until you move it away. A repository in an ignored directory, such as a cache, can stay.

#### Submodules

If the commit has a `.gitmodules` file, `ci` runs `git submodule update --init --recursive --force --checkout` after the checkout, so that submodules are at the commits that the queued commit names. This includes submodules with the setting `update = none`. `ci` also deletes changes and untracked files in them, and keeps ignored files.
The first run clones each submodule into the managed working tree. If a submodule cannot be updated, for example because its commit is not pushed, the run fails and `ci wait` prints the reason.
As always, git adds the URL of each submodule to the configuration of your repository. It does not change a URL that is already there. If the URL in `.gitmodules` changes later, run `git submodule sync`.

#### Ignored files

- **`ci` never copies ignored files from your working tree.** If a check needs a file such as `.env`, or dependencies such as `node_modules`, create them in a step of that check.
- **Ignored files that a run creates are still there in the next run of the repository,** even if it runs another commit. This keeps build caches and installed dependencies, but a step must be able to deal with old ones. For example, run `npm ci` in each run instead of only when `node_modules` is missing.

#### Delete a managed working tree

`ci` does not delete these working trees. To delete one, run `git worktree remove --force --force PATH` while no run of the repository is in the queue. The next run creates it again.

## Sign off a commit

```sh
git push
ci
```

After all checks of a run have finished, the daemon calls `gh api` once for each check and sets a commit status on the commit.
The status is named `signoff/<check name>`, for example `signoff/ios`. A check with `signoff: false` gets no status.
`gh` handles authentication and chooses the repository from the remotes. If you have several, choose one with `gh repo set-default`. `ci` ignores `GH_REPO`.

You can limit this to some of the checks with `--check`, for example `ci --check ios`.

| Result of the check | Status | Description, for example |
| --- | --- | --- |
| Every step passed. | `success` | `2/2 steps passed in 41.37s` |
| A step failed, exceeded its `timeout`, or could not start. | `failure` | `1/2 steps failed: test (exit 1)` |
| The check did not finish, because `--fail-fast` stopped it. | none | |

The description names the failed steps and is at most 140 characters long. It contains no output and no error messages, because anyone who can see the repository can read it.

**An interrupted run sets no status at all**, even for checks that had already passed or failed. A run is interrupted by `ci cancel`, `ci daemon stop --force`, or `ci daemon restart --force`, or because the daemon received a signal or was killed, or the machine stopped. Such a run does not tell whether the commit is good.
A run counts as interrupted only until all of its checks have finished and `ci` starts to set statuses. After that, its result is final. If the daemon is killed or the machine stops before all statuses are set, the next daemon sets the others, and the run ends with the result of its checks. GitHub can then show the same status twice in the history of the commit.
The next daemon leaves out a status if a later run on this machine has a newer result for the same check, commit, and repository. This is the case if that run has already set its status, or if its checks have finished and it was about to set the status when its daemon stopped. A later run that is still in the queue does not count. The daemon does not know about statuses that another machine or a person has set meanwhile, and replaces them.
A run that could not start, for example because a submodule is missing, sets no status either.
A status that an earlier run has set stays in these cases. Otherwise, the last run that sets it wins: a `failure` replaces a `success`, and the other way round.

There is also no status if any of these is true:

- You used `--step`.
- The GitHub repository does not have the commit. `ci` asks GitHub, in the same repository that receives the status.
- `ci` cannot ask GitHub, for example because `gh` is not installed, the network is down, or you do not have access. `ci` waits at most one minute for each request.
- A check passed, but after all checks have finished, the working tree of the run has uncommitted or untracked changes, or its `HEAD` is another commit. Ignored files do not count. A check that failed still gets its `failure`.

`ci wait` prints each status, or the reason why there is none. Without `--signoff`, a missing status does not make the run fail.
With `--signoff`, the run fails with 1 if a check that passed could not be signed off. `--signoff` does not override `signoff: false` in the config.
In both cases, the run fails with 1 if a request that sets a status fails.

A run uses its own working tree, so what you do in yours does not affect it.
`ci` looks at that working tree only once, at the end. It does not detect a change that the steps make and undo.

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
id=$(go run . | cut -d' ' -f2) && go run . wait "$id"
```

## License

[BSD 3-Clause](LICENSE)

## See also

- [Rails `ActiveSupport::ContinuousIntegration`](https://redirect.github.com/rails/rails/blob/main/activesupport/lib/active_support/continuous_integration.rb): a Ruby DSL for CI steps, which `bin/ci` runs from `config/ci.rb`.
- [gh-signoff](https://redirect.github.com/basecamp/gh-signoff): a GitHub CLI extension that signs off commits with a commit status.
