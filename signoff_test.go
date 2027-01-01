package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/toqoz/gopwt/v3/assert"
)

// descriptions returns the descriptions of the status requests in order.
func (f *signoffFixture) descriptions() []string {
	var descriptions []string
	for _, arg := range f.request() {
		if description, ok := strings.CutPrefix(arg, "description="); ok {
			descriptions = append(descriptions, description)
		}
	}
	return descriptions
}

func TestFailureStatus(t *testing.T) {
	f := newSignoffFixture(t, `
checks:
  - {name: good, steps: [{name: a, run: 'true'}]}
  - name: bad
    steps:
      - {name: fine, run: 'true'}
      - {name: unit  test, run: exit 3}
      - {name: slow, run: sleep 60, timeout: 1s}
      - {name: killed, run: kill -KILL $$}
  - {name: missing, steps: [{name: start, run: [./no-such-program]}]}
  - {name: quiet, signoff: false, steps: [{name: a, run: 'false'}]}
`)
	got := f.run()
	commit := f.git("rev-parse", "HEAD")
	assert.OK(t, got.code == 1)
	assert.OK(t, got.stderr == "")
	assert.OK(t, slices.Equal(f.contexts(), []string{"signoff/good", "failure signoff/bad", "failure signoff/missing"}))
	descriptions := f.descriptions()
	assert.Require(t, len(descriptions) == 3)
	assert.OK(t, strings.HasPrefix(descriptions[0], "1/1 steps passed in "))
	const bad = "3/4 steps failed: unit test (exit 3), slow (timeout after 1s), killed (signal: killed)"
	assert.OK(t, descriptions[1] == bad)
	assert.OK(t, descriptions[2] == "1/1 steps failed: start (could not start)") // Without the path.
	assert.OK(t, strings.Count(strings.Join(f.request(), "\n"), "repos/octo/repo/statuses/"+commit) == 3)
	assert.OK(t, strings.Contains(got.stdout, "\nSigned off "+commit[:12]+` as "signoff/good"`+"\n"+
		`Set "signoff/bad" to failure for `+commit[:12]+": "+bad+"\n"))
	record := f.record("1")
	assert.OK(t, record.Statuses[1] == commitStatus{"octo/repo", "signoff/bad", "failure", bad})
}

func TestFailureStatusWithFailFast(t *testing.T) {
	f := newSignoffFixture(t, `
checks:
  - {name: slow, steps: [{name: a, run: touch ready; sleep 60}]}
  - name: bad
    steps:
      - {name: b, run: '`+waitFor+`wait_for ready; exit 1'}
      - {name: later, run: 'true'}
`)
	got := f.run("--fail-fast")
	assert.OK(t, got.code == 1)
	// Nobody knows whether slow would have passed.
	assert.OK(t, got.stderr == `ci: no signoff for "slow": the check did not finish`+"\n")
	assert.OK(t, slices.Equal(f.contexts(), []string{"failure signoff/bad"}))
	assert.OK(t, slices.Equal(f.descriptions(), []string{"1/2 steps failed: b (exit 1)"}))
}

func TestFailureStatusDespiteChanges(t *testing.T) {
	// A change puts a success in doubt, but not a failure.
	f := newSignoffFixture(t, signoffChecks)
	f.setenv("STEP_LINT", "true")
	f.setenv("STEP_A", "touch new.txt; exit 1")
	got := f.run()
	assert.OK(t, got.code == 1)
	assert.OK(t, got.stderr == `ci: no signoff for "my server": the steps left uncommitted or untracked changes`+"\n")
	assert.OK(t, slices.Equal(f.contexts(), []string{"failure signoff/web"}))
}

func TestNoFailureStatus(t *testing.T) {
	const config = `
checks:
  - {name: bad, steps: [{name: b, run: exit 1}]}
  - {name: slow, steps: [{name: a, run: 'touch ready; eval "$STEP_A"'}]}
`
	failed := func(f *signoffFixture, id string) bool { return f.record(id).Checks[0].Status == failed }

	t.Run("partial run", func(t *testing.T) {
		f := newSignoffFixture(t, config)
		got := f.run("--step", "b")
		assert.OK(t, got.code == 1)
		assert.OK(t, got.stderr == `ci: no signoff for "bad": --step selects only some of the steps`+"\n")
		assert.OK(t, f.request() == nil)
	})
	t.Run("off", func(t *testing.T) {
		f := newSignoffFixture(t, config)
		assert.OK(t, f.run("--no-signoff").code == 1)
		assert.OK(t, f.request() == nil)
	})
	t.Run("unpushed commit", func(t *testing.T) {
		f := newSignoffFixture(t, config)
		f.commit()
		got := f.run()
		assert.OK(t, got.code == 1)
		assert.OK(t, strings.Contains(got.stderr, `ci: no signoff for "bad": the commit is not pushed`))
		assert.OK(t, f.request() == nil)
	})
	for name, stop := range map[string]func(f *signoffFixture, id string){
		"canceled":          func(f *signoffFixture, id string) { f.ci("cancel", id) },
		"daemon is stopped": func(f *signoffFixture, id string) { f.ci("daemon", "stop", "--force") },
		"daemon is killed":  func(f *signoffFixture, id string) { f.killDaemon() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignoffFixture(t, config)
			f.setenv("STEP_A", "sleep 60")
			id := f.enqueue()
			f.waitReady()
			assert.Require(t, eventually(func() bool { return failed(f, id) }))
			stop(f, id)
			got := f.ci("wait", id)
			assert.OK(t, got.code == 143 || got.code == 137)
			assert.OK(t, f.request() == nil && f.record(id).Statuses == nil)
		})
	}
}

func TestFailedRequestForFailure(t *testing.T) {
	f := newSignoffFixture(t, signoffChecks)
	f.setenv("STEP_LINT", "true")
	f.setenv("STEP_A", "false")
	f.setenv("GH_FAIL", "context=signoff/web")
	got := f.run()
	assert.OK(t, got.code == 1)
	assert.OK(t, got.stderr == `ci: signoff failed for "web": gh: Not Found (HTTP 404)`+"\n")
	assert.OK(t, slices.Equal(f.contexts(), []string{"signoff/my server"}))
}

func TestLongDescription(t *testing.T) {
	t.Parallel()
	var c checkResult
	for i := range 20 {
		c.steps = append(c.steps, result{step: step{Name: text(fmt.Sprintf("テスト %d", i))}, status: failed, detail: "exit 1"})
	}
	got := c.description()
	assert.OK(t, utf8.RuneCountInString(got) == maxDescription && utf8.ValidString(got))
	assert.OK(t, strings.HasPrefix(got, "20/20 steps failed: テスト 0 (exit 1), ") && strings.HasSuffix(got, "…"))
}

func TestResumesSignoffOfKilledDaemon(t *testing.T) {
	web, server := "signoff/web", "signoff/my server"
	for name, c := range map[string]struct {
		blocked string // The request that is active when the daemon is killed.
		stepA   string
		args    []string
		code    int
		want    []string
	}{
		"before the first status": {blocked: "web", stepA: "true", want: []string{web, server}},
		"after the first status":  {blocked: "my server", stepA: "true", want: []string{web, server}},
		"with a failure":          {blocked: "my server", stepA: "false", code: 1, want: []string{"failure " + web, server}},
		"required":                {blocked: "my server", stepA: "true", args: []string{"--signoff"}, want: []string{web, server}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignoffFixture(t, signoffChecks)
			f.setenv("STEP_LINT", "true")
			f.setenv("STEP_A", c.stepA)
			marker := filepath.Join(t.TempDir(), "go")
			f.setenv("GH_POST_HOOK", `case "$*" in *"signoff/`+c.blocked+`"*) [ -e '`+marker+`' ] || { echo $$ > pid; touch ready; sleep 60; } ;; esac`)
			id := f.enqueue(c.args...)
			next := f.enqueue("--no-signoff", "--check", "lint")
			for range 2 { // The daemon that resumes the signoff can be killed as well.
				f.waitReady()
				pid := f.pid()
				must(t, os.Remove(filepath.Join(f.tree(), "ready")))
				f.killDaemon()
				assert.OK(t, f.ci("list").code == 0)
				assert.OK(t, gone(pid))
			}
			f.waitReady()
			// It is still too late to cancel the run.
			assert.OK(t, strings.Contains(f.ci("cancel", id).stderr, "is being signed off"))
			must(t, os.WriteFile(marker, nil, 0o644))
			f.killDaemon()

			got := f.ci("wait", id)
			assert.OK(t, got.code == c.code)
			assert.OK(t, got.stderr == "")
			assert.OK(t, slices.Equal(f.contexts(), c.want))
			assert.OK(t, strings.Count(got.stdout, f.git("rev-parse", "HEAD")[:12]) == 2)
			assert.OK(t, f.ci("wait", next).code == 0)
			_, err := os.Stat(filepath.Join(f.store.runDir(1), envName))
			assert.OK(t, os.IsNotExist(err))
		})
	}
}

func TestRecoversFinishedSignoff(t *testing.T) {
	t.Parallel()
	s := &store{dir: t.TempDir()}
	must(t, os.Mkdir(filepath.Join(s.dir, "runs"), 0o700))
	r := &runRecord{State: running, Plan: &signoffPlan{ExitCode: 1}}
	must(t, s.add(r, nil))
	must(t, os.Remove(filepath.Join(s.runDir(r.ID), envName)))
	must(t, s.recover())
	r, err := s.load(r.ID)
	must(t, err)
	assert.OK(t, r.State == finished && *r.ExitCode == 1 && r.Problems == nil && r.Plan == nil)
}

func TestResumedSignoffKeepsNewerStatuses(t *testing.T) {
	const sha, repo = "1111111111111111111111111111111111111111", "octo/repo"
	status := func(repo, context, state string) commitStatus {
		return commitStatus{Repo: repo, Context: "signoff/" + context, State: state, Description: "text"}
	}
	later := func(commit string, statuses ...commitStatus) *runRecord {
		return &runRecord{State: finished, Commit: commit, Statuses: statuses}
	}
	both := []string{"signoff/web", "failure signoff/server"}
	onlyWeb := both[:1]
	for name, c := range map[string]struct {
		later *runRecord
		want  []string
	}{
		"no later run": {nil, both},
		"later status": {later(sha, status(repo, "server", "success")), onlyWeb},
		"later plan": {&runRecord{State: running, Commit: sha, Plan: &signoffPlan{
			Pending: []commitStatus{status(repo, "server", "success")},
		}}, append(slices.Clone(onlyWeb), "signoff/server")},
		// GitHub ignores case in both names.
		"later status in another case": {later(sha, status("Octo/Repo", "SERVER", "success")), onlyWeb},
		// This run sets its statuses afterwards, unless someone cancels it.
		"later run in the queue":   {&runRecord{State: queued, Commit: sha}, both},
		"other commit":             {later(strings.Repeat("2", 40), status(repo, "server", "success")), both},
		"other repository":         {later(sha, status("octo/other", "server", "success")), both},
		"other check":              {later(sha, status(repo, "lint", "success")), both},
		"later run without status": {later(sha), both},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignoffFixture(t, signoffSteps)
			must(t, os.MkdirAll(filepath.Join(f.store.dir, "runs"), 0o700))
			r := &runRecord{State: running, Commit: sha, Plan: &signoffPlan{ExitCode: 1, Pending: []commitStatus{
				status(repo, "web", "success"), status(repo, "server", "failure"),
			}}}
			must(t, f.store.add(r, f.env))
			if c.later != nil {
				now := time.Now()
				c.later.Finished = &now
				must(t, f.store.add(c.later, f.env))
			}
			must(t, f.store.recover())
			assert.OK(t, slices.Equal(f.contexts(), c.want))
			r, err := f.store.load(1)
			must(t, err)
			assert.OK(t, r.State == finished && *r.ExitCode == 1)
			if slices.Equal(c.want, both) {
				assert.OK(t, len(r.Statuses) == 2 && r.Problems == nil)
				return
			}
			assert.OK(t, len(r.Statuses) == 1)
			assert.OK(t, slices.Equal(r.Problems, []string{`no signoff for "server": run 2 has a newer result`}))
		})
	}
}

func TestResumedSignoffLeavesNoProcesses(t *testing.T) {
	f := newSignoffFixture(t, signoffSteps)
	pidFile := filepath.Join(t.TempDir(), "pid")
	f.setenv("GH_POST_HOOK", "sleep 60 >/dev/null 2>&1 & echo $! > '"+pidFile+"'; ps -o pgid= -p $! >> '"+pidFile+"'")
	must(t, os.MkdirAll(filepath.Join(f.store.dir, "runs"), 0o700))
	r := &runRecord{State: running, Plan: &signoffPlan{Pending: []commitStatus{{Repo: "octo/repo", Context: "signoff/web", State: "success"}}}}
	must(t, f.store.add(r, f.env))
	must(t, f.store.recover())
	assert.OK(t, slices.Equal(f.contexts(), []string{"signoff/web"}))
	data, err := os.ReadFile(pidFile)
	must(t, err)
	// The process that gh has left, and the guard of its group.
	pids := strings.Fields(string(data))
	assert.Require(t, len(pids) == 2)
	for _, field := range pids {
		pid, err := strconv.Atoi(field)
		must(t, err)
		ended := gone(pid) // Much sooner than after the 60 seconds.
		assert.OK(t, ended)
		if !ended {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	r, err = f.store.load(1)
	must(t, err)
	assert.OK(t, *r.ExitCode == 0 && r.Groups == nil)
}
