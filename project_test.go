package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type projectEnv struct {
	t       *testing.T
	o       *orchestrator
	repo    string
	mux     http.Handler
	tmuxLog string
}

// newProjectEnv has a real git repository and a fake tmux that records what it
// is asked to do.
func newProjectEnv(t *testing.T) *projectEnv {
	t.Helper()
	bin, state, repo := t.TempDir(), t.TempDir(), t.TempDir()
	e := &projectEnv{t: t, repo: repo, tmuxLog: filepath.Join(bin, "log")}
	tmux := `#!/bin/sh
for a in "$@"; do printf '%s\n' "$a" >> '` + e.tmuxLog + `'; done
case "$*" in
*new-session*) printf '%%1\t/nonexistent\n' ;;
*load-buffer*) cat >> '` + e.tmuxLog + `' ;;
esac
`
	for name, body := range map[string]string{"tmux": tmux, "claude": "#!/bin/sh\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t",
		"GIT_COMMITTER_EMAIL": "t@example.com", "GIT_CONFIG_GLOBAL": "/dev/null"} {
		t.Setenv(k, v)
	}
	oldSettle, oldGone := settleBeforeMsg, managerGone
	settleBeforeMsg, managerGone = 0, 0
	t.Cleanup(func() { settleBeforeMsg, managerGone = oldSettle, oldGone })

	e.git(repo, "init", "-q", "-b", "main")
	e.commit(repo, "file.txt", "base\n")

	store := newStore(filepath.Join(state, "s.json"))
	ctl := &controller{store: store, claudeBin: "claude"}
	o, err := newOrchestrator(ctl, state, "127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	ctl.projects, e.o = o, o
	e.mux = newMux(store, ctl, false, func(*http.Request) bool { return true })
	return e
}

func (e *projectEnv) git(dir string, args ...string) string {
	e.t.Helper()
	out, err := git(dir, args...)
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *projectEnv) commit(dir, name, text string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
		e.t.Fatal(err)
	}
	e.git(dir, "add", "-A")
	e.git(dir, "commit", "-q", "-m", "change "+name)
}

func (e *projectEnv) get(id string) Project {
	e.t.Helper()
	p, err := e.o.ps.get(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

// agent sends a command the way `tonberry-king agent` does.
func (e *projectEnv) agent(token, command, task, input string) (int, string) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/agent/"+command, strings.NewReader(fmt.Sprintf(`{"task":%q,"input":%q}`, task, input)))
	r.Header.Set("X-Tonberry-Agent", token)
	e.mux.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func (e *projectEnv) must(token, command, task, input string) string {
	e.t.Helper()
	code, out := e.agent(token, command, task, input)
	if code != 200 {
		e.t.Fatalf("%s %s = %d %s", command, task, code, out)
	}
	return out
}

func (e *projectEnv) setSession(tmux, status string, since time.Time) {
	e.o.ctl.store.mu.Lock()
	defer e.o.ctl.store.mu.Unlock()
	for _, s := range e.o.ctl.store.sessions {
		if s.TmuxSession == tmux {
			s.Status, s.StatusSince = status, since
		}
	}
}

// step runs one round and waits for the gate.
func (e *projectEnv) step(id string) {
	e.t.Helper()
	e.o.step(context.Background(), e.get(id))
	for i := 0; ; i++ {
		if _, busy := e.o.gates.Load(id); !busy {
			return
		}
		if i > 1000 {
			e.t.Fatal("the gate does not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// approve lets the reviewer of a task accept it and runs the gate again.
func (e *projectEnv) approve(id, task string) {
	e.t.Helper()
	e.step(id) // starts the reviewer
	p := e.get(id)
	x := p.task(task)
	if x.Status != PTaskReviewing || x.ReviewTmux == "" {
		e.t.Fatalf("no review: %+v", x)
	}
	e.must(x.ReviewToken, "approve", "", "looks fine")
	e.step(id)
}

func (e *projectEnv) start(check, tasks string) Project {
	e.t.Helper()
	p, err := e.o.create(projectRequest{Dir: e.repo, Goal: "build it", Check: check})
	if err != nil {
		e.t.Fatal(err)
	}
	e.must(p.Token, "plan", "", `{"summary":"s","tasks":`+tasks+`}`)
	if p, err = e.o.approve(p.ID, 1); err != nil {
		e.t.Fatal(err)
	}
	return p
}

const twoTasks = `[{"id":"t1","role":"develop","title":"one","body":"b"},{"id":"t2","role":"test","title":"two","body":"b","deps":["t1"]}]`

func TestProjectFlow(t *testing.T) {
	e := newProjectEnv(t)
	p, err := e.o.create(projectRequest{Dir: e.repo, Goal: "build it", Check: "test ! -e broken"})
	if err != nil {
		t.Fatal(err)
	}
	e.must(p.Token, "plan", "", `{"summary":"s","tasks":`+twoTasks+`}`)
	e.step(p.ID)
	if got := e.get(p.ID); got.Status != ProjectApproval || got.Tasks[0].Status != PTaskPending {
		t.Fatalf("a task started without approval: %+v", got.Tasks[0])
	}
	// A revised plan cannot be approved with the old revision.
	e.must(p.Token, "plan", "", `{"summary":"s2","tasks":`+twoTasks+`}`)
	if _, err := e.o.approve(p.ID, 1); err == nil {
		t.Fatal("an outdated plan was approved")
	}
	if _, err := e.o.approve(p.ID, 2); err != nil {
		t.Fatal(err)
	}

	e.step(p.ID)
	p = e.get(p.ID)
	if p.Tasks[0].Status != PTaskRunning || p.Tasks[1].Status != PTaskPending {
		t.Fatalf("t1 = %s, t2 = %s", p.Tasks[0].Status, p.Tasks[1].Status)
	}
	worker, wt := p.Tasks[0].Token, e.o.path(p, "t1")
	if code, _ := e.agent(worker, "add", "", twoTasks); code == 200 {
		t.Fatal("a worker used a manager command")
	}
	if code, _ := e.agent("wrong", "status", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("wrong token = %d", code)
	}

	if b, _ := os.ReadFile(e.tmuxLog); strings.Count(string(b), "--model\nsonnet\n") != 1 {
		t.Fatal("only the worker should be started with the default worker model")
	}

	// Uncommitted work is refused, and a failing check sends the task back.
	os.WriteFile(filepath.Join(wt, "broken"), nil, 0o644)
	if code, _ := e.agent(worker, "done", "", "r"); code == 200 {
		t.Fatal("done accepted with uncommitted changes")
	}
	e.commit(wt, "broken", "x")
	before := e.git(e.repo, "rev-parse", p.integration())
	e.must(worker, "done", "", "r")
	e.step(p.ID)
	p = e.get(p.ID)
	if x := p.Tasks[0]; x.Status != PTaskRunning || x.Failures != 1 || !strings.Contains(x.Problem, "test ! -e broken") {
		t.Fatalf("after a failed check: %+v", x)
	}
	if e.git(e.repo, "rev-parse", p.integration()) != before {
		t.Fatal("a failing change was merged")
	}
	// The result has not been typed into the session yet, so done returns it.
	if out := e.must(worker, "done", "", "r"); !strings.Contains(out, "Not done yet") {
		t.Fatalf("done = %s", out)
	}

	e.git(wt, "rm", "-q", "broken")
	e.commit(wt, "new.txt", "new\n")
	e.must(worker, "done", "", "report of one")
	e.step(p.ID)
	if e.git(e.repo, "rev-parse", p.integration()) != before {
		t.Fatal("merged without a review")
	}
	e.approve(p.ID, "t1")
	p = e.get(p.ID)
	if p.Tasks[0].Status != PTaskMerged {
		t.Fatalf("t1 = %+v", p.Tasks[0])
	}
	if _, err := os.Stat(filepath.Join(e.o.path(p, "manager"), "new.txt")); err != nil {
		t.Fatal("the manager's checkout was not updated")
	}
	if _, err := os.Stat(wt); err == nil {
		t.Fatal("the worktree of a merged task is still there")
	}

	// t2 can start now and sees the report of t1.
	e.step(p.ID)
	p = e.get(p.ID)
	if p.Tasks[1].Status != PTaskRunning {
		t.Fatalf("t2 = %s", p.Tasks[1].Status)
	}
	if out := e.must(p.Tasks[1].Token, "status", "", ""); !strings.Contains(out, "report of one") {
		t.Fatalf("status = %s", out)
	}
	if code, _ := e.agent(p.Token, "complete", "", "r"); code == 200 {
		t.Fatal("completed with a running task")
	}
	e.must(p.Tasks[1].Token, "done", "", "no defects")
	e.step(p.ID)
	e.step(p.ID)
	if p = e.get(p.ID); p.Tasks[1].Status != PTaskMerged || !p.Idle {
		t.Fatalf("t2 = %+v, idle %v", p.Tasks[1], p.Idle)
	}

	// The notices reach the manager once it is idle.
	e.setSession(p.ManagerTmux, StatusRunning, time.Now())
	e.step(p.ID)
	if len(e.get(p.ID).Inbox) == 0 {
		t.Fatal("a busy manager was interrupted")
	}
	e.setSession(p.ManagerTmux, StatusInput, time.Now().Add(-time.Minute))
	e.step(p.ID)
	if n := len(e.get(p.ID).Inbox); n != 0 {
		t.Fatalf("%d notices left", n)
	}
	if b, _ := os.ReadFile(e.tmuxLog); !strings.Contains(string(b), "report of one") {
		t.Fatal("the manager did not get the report")
	}

	e.must(p.Token, "complete", "", "all good")
	if _, err := os.Stat(filepath.Join(e.repo, "new.txt")); err == nil {
		t.Fatal("the base branch changed before the user merged")
	}
	os.WriteFile(filepath.Join(e.repo, "file.txt"), []byte("edited"), 0o644)
	if _, err := e.o.mergeIntoBase(p.ID); err == nil {
		t.Fatal("merged into a dirty working tree")
	}
	e.git(e.repo, "checkout", "-q", "file.txt")
	if _, err := e.o.mergeIntoBase(p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.repo, "new.txt")); err != nil {
		t.Fatal("the result is not in the base branch")
	}
	if err := e.o.remove(p.ID); err != nil {
		t.Fatal(err)
	}
	if out := e.git(e.repo, "branch", "--list", "tonberry/*"); out != "" {
		t.Fatalf("branches left: %s", out)
	}
	if out := e.git(e.repo, "worktree", "list"); strings.Contains(out, "\n") {
		t.Fatalf("worktrees left: %s", out)
	}
}

func TestProjectConflictIsSentBack(t *testing.T) {
	e := newProjectEnv(t)
	p := e.start("", `[{"id":"t1","role":"develop","title":"a","body":"b"},{"id":"t2","role":"develop","title":"b","body":"b"}]`)
	e.step(p.ID)
	p = e.get(p.ID)
	for _, x := range p.Tasks {
		if x.Status != PTaskRunning {
			t.Fatalf("%s = %s", x.ID, x.Status)
		}
		e.commit(e.o.path(p, x.ID), "file.txt", x.ID+"\n")
		e.must(x.Token, "done", "", "r")
	}
	e.step(p.ID) // checks t1
	e.approve(p.ID, "t1")
	e.step(p.ID)
	p = e.get(p.ID)
	if p.Tasks[0].Status != PTaskMerged {
		t.Fatalf("t1 = %+v", p.Tasks[0])
	}
	// t2 was checked before t1 was merged, so the conflict shows after its review.
	e.approve(p.ID, "t2")
	p = e.get(p.ID)
	if x := p.Tasks[1]; x.Status != PTaskRunning || !strings.Contains(x.Problem, "file.txt") {
		t.Fatalf("t2 = %+v", x)
	}
	if got := e.git(e.repo, "show", p.integration()+":file.txt"); got != "t1" {
		t.Fatalf("integration has %q", got)
	}
}

func TestProjectReview(t *testing.T) {
	e := newProjectEnv(t)
	runs := filepath.Join(t.TempDir(), "runs")
	p := e.start("echo x >> '"+runs+"'", twoTasks)
	e.step(p.ID)
	p = e.get(p.ID)
	worker, wt := p.Tasks[0].Token, e.o.path(p, "t1")
	before := e.git(e.repo, "rev-parse", p.integration())
	// submit hands in a new version and returns the task with its reviewer.
	submit := func(text string) *ProjectTask {
		t.Helper()
		e.commit(wt, "new.txt", text)
		e.o.update(p.ID, func(p *Project) error { p.Tasks[0].Outbox = nil; return nil }) // as if delivered
		e.must(worker, "done", "", "report "+text)
		e.step(p.ID)
		e.step(p.ID)
		x := e.get(p.ID).Tasks[0]
		if x.Status != PTaskReviewing || x.ReviewToken == "" || x.ReviewTmux == "" || x.ReviewTmux == x.Tmux {
			t.Fatalf("no review: %+v", x)
		}
		return x
	}

	first := submit("v1")
	if got := e.git(e.o.path(p, "t1-review"), "diff", "--name-only", "HEAD^1", "HEAD"); got != "new.txt" {
		t.Fatalf("the reviewer sees %q", got)
	}
	if out := e.must(first.ReviewToken, "status", "", ""); !strings.Contains(out, "report v1") {
		t.Fatalf("status = %s", out)
	}
	for token, command := range map[string]string{first.ReviewToken: "done", worker: "approve", p.Token: "approve"} {
		if code, _ := e.agent(token, command, "", "x"); code == 200 {
			t.Fatalf("%s was accepted from the wrong agent", command)
		}
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/projects", nil))
	if strings.Contains(w.Body.String(), first.ReviewToken) {
		t.Fatal("the list contains the reviewer's token")
	}

	e.must(first.ReviewToken, "changes", "", "off by one")
	x := e.get(p.ID).Tasks[0]
	if x.Status != PTaskRunning || x.Rejected != 1 || len(x.Outbox) != 1 || !strings.Contains(x.Outbox[0], "off by one") {
		t.Fatalf("after changes: %+v", x)
	}
	if code, _ := e.agent(first.ReviewToken, "approve", "", "x"); code != http.StatusUnauthorized {
		t.Fatalf("an old reviewer got %d", code)
	}

	// The next round is a new session, which knows the earlier findings.
	second := submit("v2")
	if second.ReviewTmux == first.ReviewTmux {
		t.Fatal("the reviewer's session was reused")
	}
	if out := e.must(second.ReviewToken, "status", "", ""); !strings.Contains(out, "off by one") {
		t.Fatalf("status = %s", out)
	}
	// A reviewer that dies is replaced; the developer's work is kept.
	e.setSession(second.ReviewTmux, StatusEnded, time.Now())
	e.step(p.ID)
	if x = e.get(p.ID).Tasks[0]; x.Status != PTaskBlocked || !x.InReview {
		t.Fatalf("after the reviewer died: %+v", x)
	}
	e.must(p.Token, "retry", "t1", "")
	e.step(p.ID)
	x = e.get(p.ID).Tasks[0]
	if x.Status != PTaskReviewing || x.ReviewTmux == second.ReviewTmux || x.Launches != 1 {
		t.Fatalf("after retry: %+v", x)
	}

	// Too many rounds go to the manager.
	e.must(x.ReviewToken, "changes", "", "still wrong")
	e.must(submit("v3").ReviewToken, "changes", "", "again")
	if x = e.get(p.ID).Tasks[0]; x.Status != PTaskBlocked || x.InReview || x.Rejected != maxRejections {
		t.Fatalf("after %d reviews: %+v", maxRejections, x)
	}
	e.must(p.Token, "message", "t1", "do it this way")
	if x = e.get(p.ID).Tasks[0]; x.Status != PTaskRunning || x.Rejected != 0 {
		t.Fatalf("after message: %+v", x)
	}

	last := submit("v4")
	if e.git(e.repo, "rev-parse", p.integration()) != before {
		t.Fatal("merged without approval")
	}
	e.must(last.ReviewToken, "approve", "", "note for the manager")
	e.step(p.ID)
	p = e.get(p.ID)
	if p.Tasks[0].Status != PTaskMerged || !strings.Contains(strings.Join(p.Inbox, ""), "note for the manager") {
		t.Fatalf("after approval: %+v %v", p.Tasks[0], p.Inbox)
	}
	// The branch did not move during the review, so the check ran once per version.
	if b, _ := os.ReadFile(runs); strings.Count(string(b), "x") != 4 {
		t.Fatalf("the check ran %d times", strings.Count(string(b), "x"))
	}
	if _, err := os.Stat(e.o.path(p, "t1-review")); err == nil {
		t.Fatal("the reviewer's worktree is still there")
	}
}

func TestProjectStuckAgents(t *testing.T) {
	e := newProjectEnv(t)
	p := e.start("", twoTasks)
	e.step(p.ID)
	long := time.Now().Add(-time.Hour)
	// Each reminder is queued in one round and typed in the next.
	for i := 0; i < 2*maxNudges+1; i++ {
		e.setSession(e.get(p.ID).Tasks[0].Tmux, StatusInput, long)
		e.step(p.ID)
	}
	if x := e.get(p.ID).Tasks[0]; x.Status != PTaskBlocked || x.Nudges != maxNudges {
		t.Fatalf("an idle agent: %+v", x)
	}
	e.must(p.Token, "message", "t1", "go on")
	if x := e.get(p.ID).Tasks[0]; x.Status != PTaskRunning {
		t.Fatalf("after message: %+v", x)
	}
	e.setSession(e.get(p.ID).Tasks[0].Tmux, StatusEnded, long)
	e.step(p.ID)
	if x := e.get(p.ID).Tasks[0]; x.Status != PTaskBlocked {
		t.Fatalf("an ended session: %+v", x)
	}
	if code, _ := e.agent(p.Token, "message", "t1", "hello"); code == 200 {
		t.Fatal("a message to an agent that is gone was accepted")
	}
	old := e.get(p.ID).Tasks[0].Token
	e.must(p.Token, "retry", "t1", "")
	e.step(p.ID)
	if x := e.get(p.ID).Tasks[0]; x.Status != PTaskRunning || x.Token == old || x.Launches != 2 {
		t.Fatalf("after retry: %+v", x)
	}
	if _, err := e.o.cancel(p.ID); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.agent(e.get(p.ID).Tasks[0].Token, "done", "", "r"); code == 200 {
		t.Fatal("an agent of a canceled project was accepted")
	}
}

// A manager that has ended is replaced when the project needs it.
func TestProjectManagerRestart(t *testing.T) {
	e := newProjectEnv(t)
	p := e.start("", twoTasks)
	past := time.Now().Add(-time.Hour)
	first := p.ManagerTmux
	e.step(p.ID)
	if got := e.get(p.ID); got.ManagerTmux != first {
		t.Fatal("a manager that is alive was replaced")
	}

	// A session looks ended for a moment during /clear.
	managerGone = time.Hour
	e.setSession(first, StatusEnded, past)
	e.step(p.ID)
	if got := e.get(p.ID); got.ManagerTmux != first {
		t.Fatal("the manager was replaced at once")
	}
	managerGone = 0
	e.step(p.ID)
	second := e.get(p.ID).ManagerTmux
	if second == first || !e.o.alive(second) {
		t.Fatalf("not replaced: %s", second)
	}
	if b, _ := os.ReadFile(e.tmuxLog); !strings.Contains(string(b), "kill-session\n-t\n="+first+"\n") {
		t.Fatal("the old session was not cleaned up")
	}
	if len(e.get(p.ID).Inbox) == 0 {
		t.Fatal("the messages were dropped")
	}
	e.setSession(second, StatusInput, past)
	e.step(p.ID)
	if in := e.get(p.ID).Inbox; len(in) != 0 {
		t.Fatalf("not delivered to the new manager: %q", in)
	}

	// Nothing for it to do while a task runs.
	w := e.o.managers[p.ID]
	w.last = time.Now().Add(-2 * managerWaitResets)
	e.setSession(second, StatusEnded, past)
	e.step(p.ID)
	if got := e.get(p.ID); got.ManagerTmux != second {
		t.Fatal("replaced without need")
	}

	// It ended after it was told that nothing can start. A new server, which
	// has lost the session, goes on too.
	e.o.update(p.ID, func(p *Project) error {
		p.block(p.Tasks[0], "x")
		p.checkIdle()
		p.Inbox = nil
		return nil
	})
	e.o.ctl.store.clearEnded()
	e.o.managers = map[string]*managerWatch{}
	e.step(p.ID)
	third := e.get(p.ID).ManagerTmux
	if third == second || !e.o.alive(third) {
		t.Fatal("not replaced in an idle project")
	}

	// A failing launch is repeated, but not at once.
	e.setSession(third, StatusEnded, past)
	e.o.ctl.claudeBin = "no-such-claude"
	w = e.o.managers[p.ID]
	w.last = time.Now().Add(-w.wait())
	for range 3 {
		e.step(p.ID)
	}
	if got := e.get(p.ID); w.restarts != 2 || !strings.Contains(got.Log[len(got.Log)-1].Detail, "next try in 2m0s") {
		t.Fatalf("restarts = %d, log: %+v", w.restarts, got.Log[len(got.Log)-1])
	}
	e.o.ctl.claudeBin = "claude"
	w.last = time.Now().Add(-w.wait())
	e.step(p.ID)
	fourth := e.get(p.ID).ManagerTmux
	if fourth == third {
		t.Fatal("not repeated")
	}

	if _, err := e.o.cancel(p.ID); err != nil {
		t.Fatal(err)
	}
	e.setSession(fourth, StatusEnded, past)
	e.o.keepManager(p.ID)
	if got := e.get(p.ID); got.ManagerTmux != fourth {
		t.Fatal("a canceled project got a manager")
	}
}

func TestManagerWait(t *testing.T) {
	for n, want := range map[int]time.Duration{0: 0, 1: time.Minute, 3: 4 * time.Minute, 6: maxManagerWait, 1000: maxManagerWait} {
		if got := (&managerWatch{restarts: n}).wait(); got != want {
			t.Errorf("%d: %s, want %s", n, got, want)
		}
	}
}

// The manager chooses how many agents work at once, within the user's limit.
func TestProjectParallel(t *testing.T) {
	e := newProjectEnv(t)
	p, err := e.o.create(projectRequest{Dir: e.repo, Goal: "build it", MaxParallel: 3})
	if err != nil {
		t.Fatal(err)
	}
	var specs []string
	for i := 1; i <= 5; i++ {
		specs = append(specs, fmt.Sprintf(`{"id":"t%d","role":"test","title":"t","body":"b"}`, i))
	}
	tasks := `"tasks":[` + strings.Join(specs, ",") + `]}`
	running := func(want int) {
		t.Helper()
		e.step(p.ID)
		n := 0
		for _, x := range e.get(p.ID).Tasks {
			if x.active() {
				n++
			}
		}
		if n != want {
			t.Fatalf("%d tasks are active, want %d", n, want)
		}
	}
	limit := func(n string) int {
		w := httptest.NewRecorder()
		e.mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/projects/"+p.ID+"/limit", strings.NewReader(`{"max_parallel":`+n+`}`)))
		return w.Code
	}

	for _, n := range []string{"0", "-1", "4"} {
		if code, _ := e.agent(p.Token, "plan", "", `{"summary":"s","parallel":`+n+`,`+tasks); code == 200 {
			t.Fatalf("a plan with parallel %s was accepted", n)
		}
	}
	e.must(p.Token, "plan", "", `{"summary":"s","parallel":1,"parallel_why":"slow build",`+tasks)
	if got := e.get(p.ID); got.parallel() != 1 || got.ParallelWhy != "slow build" {
		t.Fatalf("plan: %d %q", got.parallel(), got.ParallelWhy)
	}
	e.must(p.Token, "plan", "", `{"summary":"s",`+tasks) // a new plan replaces the old choice
	if got := e.get(p.ID); got.parallel() != 2 || got.ParallelWhy != "" {
		t.Fatalf("default: %d %q", got.parallel(), got.ParallelWhy)
	}
	if code, _ := e.agent(p.Token, "parallel", "3", "r"); code == 200 {
		t.Fatal("changed outside the plan before the approval")
	}
	if _, err := e.o.approve(p.ID, 2); err != nil {
		t.Fatal(err)
	}
	running(2)

	for _, n := range []string{"4", "0", "", "x"} {
		if code, _ := e.agent(p.Token, "parallel", n, "r"); code == 200 {
			t.Fatalf("parallel %q was accepted", n)
		}
	}
	if code, _ := e.agent(e.get(p.ID).Tasks[0].Token, "parallel", "3", "r"); code == 200 {
		t.Fatal("a worker changed it")
	}
	e.must(p.Token, "parallel", "3", "independent tasks")
	running(3)

	// Raising the limit starts nothing by itself, but the manager hears of it.
	for _, n := range []string{"0", "9"} {
		if limit(n) == 200 {
			t.Fatalf("limit %s was accepted", n)
		}
	}
	if code := limit("4"); code != 200 {
		t.Fatalf("limit = %d", code)
	}
	running(3)
	if in := strings.Join(e.get(p.ID).Inbox, "\n"); !strings.Contains(in, "to 4") {
		t.Fatalf("inbox: %s", in)
	}

	// A lower limit wins over the manager's choice and stops nobody.
	if code := limit("1"); code != 200 {
		t.Fatalf("limit = %d", code)
	}
	running(3)
	if n := func() int { p := e.get(p.ID); return p.parallel() }(); n != 1 {
		t.Fatalf("parallel = %d", n)
	}
	e.must(p.Token, "cancel", "t1", "")
	running(2)

	// Projects saved by earlier versions keep using their whole limit.
	if old := (&Project{MaxParallel: 5}); old.parallel() != 5 {
		t.Fatalf("old project: %d", old.parallel())
	}
}

func TestAddTasksValidation(t *testing.T) {
	ok := taskSpec{ID: "t1", Role: RoleDevelop, Title: "a", Body: "b"}
	for name, specs := range map[string][]taskSpec{
		"none":        {},
		"path":        {{ID: "../t1", Role: RoleDevelop, Title: "a", Body: "b"}},
		"reserved":    {{ID: "gate", Role: RoleDevelop, Title: "a", Body: "b"}},
		"duplicate":   {ok, ok},
		"role":        {{ID: "t1", Role: "boss", Title: "a", Body: "b"}},
		"no body":     {{ID: "t1", Role: RoleDevelop, Title: "a"}},
		"unknown dep": {{ID: "t1", Role: RoleDevelop, Title: "a", Body: "b", Deps: []string{"t9"}}},
		"cycle":       {{ID: "t1", Role: RoleDevelop, Title: "a", Body: "b", Deps: []string{"t2"}}, {ID: "t2", Role: RoleTest, Title: "a", Body: "b", Deps: []string{"t1"}}},
	} {
		p := &Project{}
		if err := p.addTasks(specs); err == nil || len(p.Tasks) != 0 {
			t.Errorf("%s: accepted", name)
		}
	}
	p := &Project{}
	if err := p.addTasks([]taskSpec{ok, {Role: RoleTest, Title: "a", Body: "b", Deps: []string{"t1"}}}); err != nil || p.Tasks[1].ID != "t2" {
		t.Fatalf("%v %+v", err, p.Tasks)
	}
}

func TestProjectRoutes(t *testing.T) {
	e := newProjectEnv(t)
	p := e.start("", twoTasks)
	e.step(p.ID)
	remote := newMux(e.o.ctl.store, &controller{store: e.o.ctl.store, remote: true, projects: e.o}, true, func(*http.Request) bool { return true })
	do := func(h http.Handler, method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader("{}")))
		return w
	}
	for _, h := range []http.Handler{e.mux, remote} {
		w := do(h, "GET", "/api/projects")
		if w.Code != 200 || !strings.Contains(w.Body.String(), p.ID) {
			t.Fatalf("list = %d %s", w.Code, w.Body)
		}
		if b := w.Body.String(); strings.Contains(b, p.Token) || strings.Contains(b, e.get(p.ID).Tasks[0].Token) {
			t.Fatal("the list contains agent tokens")
		}
	}
	for _, path := range []string{"/api/projects", "/api/projects/" + p.ID + "/cancel", "/api/projects/" + p.ID + "/approve", "/api/projects/" + p.ID + "/limit", "/agent/status"} {
		if w := do(remote, "POST", path); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
			t.Errorf("remote POST %s = %d", path, w.Code)
		}
	}
	// A new server continues with the saved projects.
	again, err := newProjectStore(e.o.ps.path)
	if err != nil || len(again.snapshot()) != 1 {
		t.Fatalf("reload: %v", err)
	}
}

// A session keeps belonging to its project when its ID changes.
func TestProjectSessionHandover(t *testing.T) {
	s := newStore(filepath.Join(t.TempDir(), "s.json"))
	s.addStarting("tk-x", "%1", "/sock", launchOptions{dir: "/tmp", note: "t1", project: "p"})
	ev := map[string]any{"hook_event_name": "SessionStart", "_pid": 42.0, "_tmux_pane": "%1", "_tmux_socket": "/sock", "cwd": "/tmp"}
	for _, id := range []string{"a", "b"} {
		ev["session_id"] = id
		s.apply(ev)
		got, ok := s.byTmuxSession("tk-x")
		if !ok || got.ID != id || got.ProjectID != "p" || got.Note != "t1" {
			t.Fatalf("%s: %+v", id, got)
		}
		ev["source"] = "clear"
	}
}

func TestWorkerArgs(t *testing.T) {
	for in, want := range map[string]string{
		"":                            "--model sonnet",
		"--effort high":               "--model sonnet --effort high",
		"--model opus":                "--model opus",
		"--effort high --model=haiku": "--effort high --model=haiku",
	} {
		if got := strings.Join(workerArgs(in), " "); got != want {
			t.Errorf("workerArgs(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHasDraft(t *testing.T) {
	for screen, want := range map[string]bool{
		"x\n❯\u00a0\n---":                       false,
		"x\n❯\u00a0\x1b[2mTry this\x1b[0m\n---": false,
		"x\n❯\u00a0half a sent\n---":            true,
		"no prompt":                             false,
	} {
		if got := hasDraft(screen); got != want {
			t.Errorf("hasDraft(%q) = %v", screen, got)
		}
	}
}

func TestProjectPause(t *testing.T) {
	e := newProjectEnv(t)
	started := filepath.Join(t.TempDir(), "started")
	check := "if test -e slow.txt && ! test -e '" + started + "'; then touch '" + started + "'; sleep 60; fi"
	p := e.start(check, `[{"id":"t1","role":"develop","title":"a","body":"b"},{"id":"t2","role":"develop","title":"b","body":"b"}]`)
	e.step(p.ID)
	p = e.get(p.ID)
	t1, t2 := p.Tasks[0], p.Tasks[1]

	// t1 is in review and t2 has uncommitted work.
	e.commit(e.o.path(p, "t1"), "one.txt", "1\n")
	e.must(t1.Token, "done", "", "r")
	e.step(p.ID)
	e.step(p.ID)
	review := e.get(p.ID).Tasks[0]
	if review.ReviewTmux == "" {
		t.Fatalf("no review: %+v", review)
	}
	draft := filepath.Join(e.o.path(p, "t2"), "slow.txt")
	os.WriteFile(draft, []byte("draft"), 0o644)
	e.o.update(p.ID, func(p *Project) error { p.Tasks[1].Problem = "fix this"; return nil })

	stale := e.get(p.ID)
	if _, err := e.o.pause(p.ID); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(e.tmuxLog)
	for _, name := range []string{p.ManagerTmux, t2.Tmux, review.ReviewTmux} {
		if !strings.Contains(string(b), "kill-session\n-t\n="+name+"\n") {
			t.Fatalf("%s was not stopped", name)
		}
		e.setSession(name, StatusEnded, time.Now())
	}
	if code, _ := e.agent(p.Token, "status", "", ""); code == 200 {
		t.Fatal("an agent of a paused project was served")
	}
	if _, err := e.o.pause(p.ID); err == nil {
		t.Fatal("paused twice")
	}
	if _, err := e.o.startManager(p.ID); err == nil {
		t.Fatal("a paused project got a manager")
	}

	// A round that was under way neither starts nor blocks anything.
	e.o.step(context.Background(), stale)
	p = e.get(p.ID)
	if p.ManagerTmux != "" || p.Tasks[0].Status != PTaskReviewing || p.Tasks[0].ReviewToken != "" || p.Tasks[1].Status != PTaskPending {
		t.Fatalf("t1 = %+v, t2 = %+v", p.Tasks[0], p.Tasks[1])
	}
	// The state survives a restart of the server.
	ps, err := newProjectStore(e.o.ps.path)
	if err != nil {
		t.Fatal(err)
	}
	if saved, _ := ps.get(p.ID); !saved.Paused {
		t.Fatal("not saved")
	}
	e.o.ps = ps

	if _, err := e.o.resume(p.ID); err != nil {
		t.Fatal(err)
	}
	e.step(p.ID)
	p = e.get(p.ID)
	if !e.o.alive(p.ManagerTmux) || p.Tasks[0].ReviewTmux == "" || p.Tasks[1].Status != PTaskRunning || p.Tasks[1].Launches != 2 {
		t.Fatalf("not resumed: t1 = %+v, t2 = %+v", p.Tasks[0], p.Tasks[1])
	}
	if _, err := os.Stat(draft); err != nil {
		t.Fatal("uncommitted work was lost")
	}
	if out := e.must(p.Tasks[1].Token, "status", "", ""); !strings.Contains(out, "fix this") {
		t.Fatalf("the new agent does not see the last problem: %s", out)
	}

	// Pausing stops a running check, which starts over later.
	e.commit(e.o.path(p, "t2"), "slow.txt", "x")
	e.must(p.Tasks[1].Token, "done", "", "r")
	e.o.step(context.Background(), e.get(p.ID))
	wait := func(what string, ok func() bool) {
		t.Helper()
		for i := 0; !ok(); i++ {
			if i > 1000 {
				t.Fatal(what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait("the check does not start", func() bool { _, err := os.Stat(started); return err == nil })
	if _, err := e.o.pause(p.ID); err != nil {
		t.Fatal(err)
	}
	wait("the check was not stopped", func() bool { _, busy := e.o.gates.Load(p.ID); return !busy })
	if x := e.get(p.ID).Tasks[1]; x.Status != PTaskChecking || x.Failures != 0 {
		t.Fatalf("t2 = %+v", x)
	}
	if _, err := e.o.resume(p.ID); err != nil {
		t.Fatal(err)
	}
	e.step(p.ID)
	if x := e.get(p.ID).Tasks[1]; x.Status != PTaskReviewing {
		t.Fatalf("t2 = %+v", x)
	}
}
