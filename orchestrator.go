package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed agents
var agentFS embed.FS

const (
	projectTick     = 2 * time.Second
	gateTimeout     = 30 * time.Minute
	gitTimeout      = 2 * time.Minute
	maxGateFailures = 5
	maxRejections   = 3 // reviews that ask for changes before the manager has to look
	maxNudges       = 2
	// The manager keeps the user's own default model.
	defaultWorkerModel = "sonnet"
	// A manager that keeps ending is replaced ever more slowly, but never given
	// up on: the cause, such as a usage limit, may pass.
	minManagerWait    = time.Minute
	maxManagerWait    = 30 * time.Minute
	managerWaitResets = time.Hour // without a restart; must be longer than maxManagerWait
	maxGateOutput     = 6000      // what the agent gets back; the full output is in a file
)

// Variables so tests can shorten them.
var (
	idleBeforeNudge = time.Minute      // a worker that stopped without reporting
	settleBeforeMsg = 2 * time.Second  // an idle session may be about to start its next turn
	managerGone     = 10 * time.Second // a session also looks ended for a moment during /clear
)

// "integration", "manager" and "gate" cannot match.
var taskIDRe = regexp.MustCompile(`^t[a-z0-9]*[0-9][a-z0-9]*$`)

// orchestrator runs the projects: it starts agents, passes messages to them
// and merges their work. The manager agent decides what is to be done; the
// limits (approval, parallelism, the gate) are enforced here.
type orchestrator struct {
	ctl   *controller
	ps    *projectStore
	root  string // <root>/<project>/ holds the worktrees, prompts and gate logs
	addr  string
	exe   string
	gates sync.Map // project ID -> context.CancelFunc of its busy gate

	managerMu sync.Mutex // held while a manager is started, so that there is only one
	managers  map[string]*managerWatch
}

// managerWatch is what the server remembers about replacing a project's
// manager. It is not saved: a new server may try again at once.
type managerWatch struct {
	goneSince time.Time // zero while the manager is alive
	restarts  int       // in a row
	last      time.Time // the last restart
}

// wait is how long after the last restart the next one may follow.
func (w *managerWatch) wait() time.Duration {
	if w.restarts == 0 {
		return 0
	}
	return min(minManagerWait<<min(w.restarts-1, 10), maxManagerWait)
}

func newOrchestrator(ctl *controller, dir, addr string) (*orchestrator, error) {
	ps, err := newProjectStore(filepath.Join(dir, "projects.json"))
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	root, err := filepath.Abs(filepath.Join(dir, "projects"))
	if err != nil {
		return nil, err
	}
	return &orchestrator{ctl: ctl, ps: ps, root: root, addr: addr, exe: exe, managers: map[string]*managerWatch{}}, nil
}

func (o *orchestrator) path(p Project, name string) string { return filepath.Join(o.root, p.ID, name) }

func git(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		return s, fmt.Errorf("git %s: %v: %s", args[0], err, truncate(s, 2000))
	}
	return s, nil
}

func (o *orchestrator) update(id string, fn func(p *Project) error) (Project, error) {
	p, err := o.ps.update(id, fn)
	if err == nil {
		o.ctl.store.poke()
	}
	return p, err
}

// ---- human actions ----

type projectRequest struct {
	Name        string `json:"name"`
	Dir         string `json:"dir"`
	Goal        string `json:"goal"`
	Check       string `json:"check"`
	WorkerArgs  string `json:"worker_args"`
	MaxParallel int    `json:"max_parallel"`
}

// create sets up the integration branch and the worktrees and starts the manager.
func (o *orchestrator) create(req projectRequest) (Project, error) {
	goal := strings.TrimSpace(req.Goal)
	if goal == "" {
		return Project{}, errors.New("a goal is required")
	}
	dir, err := expandDir(req.Dir)
	if err != nil {
		return Project{}, err
	}
	if dir, err = git(dir, "rev-parse", "--show-toplevel"); err != nil {
		return Project{}, errors.New("the directory must be in a git repository")
	}
	base, err := git(dir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return Project{}, errors.New("check out a branch in the repository first (HEAD is detached)")
	}
	if _, err := git(dir, "rev-parse", "--verify", "HEAD^{commit}"); err != nil {
		return Project{}, errors.New("the repository has no commits yet")
	}
	if req.MaxParallel == 0 {
		req.MaxParallel = defaultMaxParallel
	}
	if err := checkLimit(req.MaxParallel); err != nil {
		return Project{}, err
	}
	token, err := newToken()
	if err != nil {
		return Project{}, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = deriveTitle(goal)
	}
	rb := make([]byte, 4)
	rand.Read(rb)
	now := time.Now()
	p := Project{ID: hex.EncodeToString(rb), Name: truncate(name, 80), Goal: goal, Dir: dir, Base: base,
		Check: strings.TrimSpace(req.Check), MaxParallel: req.MaxParallel, Parallel: min(defaultParallel, req.MaxParallel), WorkerArgs: strings.TrimSpace(req.WorkerArgs),
		Status: ProjectPlanning, Token: token, CreatedAt: now, UpdatedAt: now}
	p.log("Created", "from "+base)

	if err := o.setup(p); err != nil {
		o.cleanup(p, true)
		return Project{}, err
	}
	o.managerMu.Lock() // or keepManager could be faster
	defer o.managerMu.Unlock()
	if err := o.ps.add(&p); err != nil {
		o.cleanup(p, true)
		return Project{}, err
	}
	return o.launchManager(p.ID, "started")
}

func (o *orchestrator) setup(p Project) error {
	if err := os.MkdirAll(o.path(p, ""), 0o700); err != nil {
		return err
	}
	if _, err := git(p.Dir, "branch", "--no-track", p.integration(), "HEAD"); err != nil {
		return err
	}
	// Detached, so that the gate can move the branch while the manager's
	// checkout is in use.
	for _, name := range []string{"manager", "gate"} {
		if _, err := git(p.Dir, "worktree", "add", "--detach", o.path(p, name), p.integration()); err != nil {
			return err
		}
	}
	return nil
}

// cleanup removes the worktrees and, with branches set, the task branches. The
// integration branch goes only if it holds nothing that is not merged.
func (o *orchestrator) cleanup(p Project, branches bool) {
	names := []string{"manager", "gate"}
	for _, t := range p.Tasks {
		names = append(names, t.ID, reviewName(t.ID))
	}
	for _, n := range names {
		if _, err := os.Stat(o.path(p, n)); err == nil {
			if _, err := git(p.Dir, "worktree", "remove", "--force", o.path(p, n)); err != nil {
				log.Printf("project %s: %v", p.ID, err)
			}
		}
	}
	if !branches {
		return
	}
	for _, t := range p.Tasks {
		git(p.Dir, "branch", "-D", p.taskBranch(t.ID)) // most were never created
	}
	if _, err := git(p.Dir, "merge-base", "--is-ancestor", p.integration(), "refs/heads/"+p.Base); err == nil {
		git(p.Dir, "branch", "-D", p.integration())
	}
	os.RemoveAll(o.path(p, ""))
}

// alive reports whether the tmux session name still runs an agent.
func (o *orchestrator) alive(name string) bool {
	s, ok := o.ctl.store.byTmuxSession(name)
	return ok && s.Status != StatusEnded
}

// startManager starts the manager agent, or replaces one that has ended.
func (o *orchestrator) startManager(id string) (Project, error) {
	o.managerMu.Lock()
	defer o.managerMu.Unlock()
	return o.launchManager(id, "started")
}

// launchManager is startManager for callers that hold managerMu.
func (o *orchestrator) launchManager(id, event string) (Project, error) {
	p, err := o.ps.get(id)
	if err != nil {
		return p, err
	}
	if p.finished() {
		return p, errors.New("the project has finished")
	}
	if p.Paused {
		return p, errors.New("the project is paused; resume it first")
	}
	if o.alive(p.ManagerTmux) {
		return p, errors.New("the manager is already running")
	}
	text, err := o.instructions("manager", nil)
	if err != nil {
		return p, err
	}
	// It may ask the user, but it must leave the code to the workers.
	name, err := o.launch(p, "manager", text, p.Token, "manager",
		"Run `"+o.exe+" agent status` and continue the project from there.",
		[]string{"--disallowedTools=Edit,Write,NotebookEdit,EnterWorktree"})
	if err != nil {
		return p, err
	}
	p, err = o.update(id, func(p *Project) error {
		p.ManagerTmux = name
		p.log("Manager", event)
		return nil
	})
	if err != nil || p.finished() || p.Paused { // or removed, during the launch
		o.kill(name)
	}
	return p, err
}

// needsManager reports whether the project cannot go on without its manager.
func (p *Project) needsManager() bool {
	return len(p.Inbox) > 0 || p.Status == ProjectPlanning ||
		// It was told that nothing can start, but may have ended before it acted.
		p.Status == ProjectRunning && p.Idle
}

// keepManager replaces a manager that has ended, e.g. because the computer was
// restarted, when the project needs it. The new one reads the state of the
// project first and then gets the messages in the inbox.
func (o *orchestrator) keepManager(id string) {
	o.managerMu.Lock()
	defer o.managerMu.Unlock()
	p, err := o.ps.get(id)
	if err != nil || p.finished() {
		delete(o.managers, id)
		return
	}
	if p.Paused {
		return
	}
	w := o.managers[id]
	if w == nil {
		w = &managerWatch{}
		o.managers[id] = w
	}
	now := time.Now()
	if o.alive(p.ManagerTmux) {
		w.goneSince = time.Time{}
		return
	}
	if w.goneSince.IsZero() {
		w.goneSince = now
	}
	if now.Sub(w.last) > managerWaitResets {
		w.restarts = 0
	}
	if !p.needsManager() || now.Sub(w.goneSince) < managerGone || now.Sub(w.last) < w.wait() {
		return
	}
	w.restarts++
	w.last, w.goneSince = now, time.Time{}
	// Its session may still be there, e.g. if it was removed from the
	// dashboard. Two managers would get in each other's way.
	if p.ManagerTmux != "" {
		s, _ := o.ctl.store.byTmuxSession(p.ManagerTmux)
		tmuxOutput(s.TmuxSocket, nil, "kill-session", "-t", "="+p.ManagerTmux) // usually gone
	}
	if _, err := o.launchManager(id, "restarted, because its session had ended"); err != nil {
		log.Printf("project %s: restart the manager: %v", id, err)
		o.update(id, func(p *Project) error {
			p.log("Manager", fmt.Sprintf("could not be restarted (next try in %s): %v", w.wait(), err))
			return nil
		})
	}
}

func (o *orchestrator) approve(id string, rev int) (Project, error) {
	return o.update(id, func(p *Project) error {
		if p.Status != ProjectApproval {
			return errors.New("no plan is waiting for approval")
		}
		if rev != p.PlanRev {
			return errors.New("the plan has changed; read the new version first")
		}
		p.Status = ProjectRunning
		p.log("Approved", fmt.Sprintf("plan %d", rev))
		p.notify("The user approved the plan. The server now starts the tasks.")
		return nil
	})
}

// kill ends the tmux session of an agent.
func (o *orchestrator) kill(name string) {
	if name == "" {
		return
	}
	if s, ok := o.ctl.store.byTmuxSession(name); ok && s.Status != StatusEnded {
		if _, err := tmuxOutput(s.TmuxSocket, nil, "kill-session", "-t", "="+name); err != nil {
			log.Printf("stop %s: %v", name, err)
		}
	}
}

func (o *orchestrator) killAll(p Project) {
	o.kill(p.ManagerTmux)
	for _, t := range p.Tasks {
		o.kill(t.Tmux)
		o.kill(t.ReviewTmux)
	}
}

func (o *orchestrator) cancel(id string) (Project, error) {
	p, err := o.update(id, func(p *Project) error {
		if p.finished() {
			return errors.New("the project has already finished")
		}
		p.Status = ProjectCanceled
		p.log("Canceled", "")
		return nil
	})
	if err == nil {
		o.killAll(p)
	}
	return p, err
}

// pause ends all agents and the check of a project, e.g. to shut the computer
// down. The state is saved, so resume also works after a restart.
func (o *orchestrator) pause(id string) (Project, error) {
	var sessions []string
	p, err := o.update(id, func(p *Project) (err error) {
		sessions, err = p.pause()
		return err
	})
	if err != nil {
		return p, err
	}
	if cancel, ok := o.gates.Load(id); ok {
		cancel.(context.CancelFunc)()
	}
	for _, name := range sessions {
		o.kill(name)
	}
	return p, nil
}

// resume lets a paused project go on with a new manager; run starts the other
// agents.
func (o *orchestrator) resume(id string) (Project, error) {
	p, err := o.update(id, func(p *Project) error {
		if p.finished() || !p.Paused {
			return errors.New("the project is not paused")
		}
		p.Paused = false
		p.log("Resumed", "")
		return nil
	})
	if err != nil {
		return p, err
	}
	o.managerMu.Lock()
	defer o.managerMu.Unlock()
	delete(o.managers, id) // do not wait because of earlier restarts
	if p, err = o.launchManager(id, "started again"); err != nil {
		return p, fmt.Errorf("resumed, but the manager could not be started: %w", err)
	}
	return p, nil
}

// mergeIntoBase merges the integration branch in the user's own working tree.
func (o *orchestrator) mergeIntoBase(id string) (Project, error) {
	p, err := o.ps.get(id)
	if err != nil {
		return p, err
	}
	if p.Status != ProjectReview {
		return p, errors.New("the project is not ready to be merged")
	}
	if cur, err := git(p.Dir, "symbolic-ref", "--short", "HEAD"); err != nil || cur != p.Base {
		return p, fmt.Errorf("check out %s in %s first", p.Base, p.Dir)
	}
	if st, err := git(p.Dir, "status", "--porcelain", "--untracked-files=no"); err != nil || st != "" {
		return p, fmt.Errorf("%s has uncommitted changes; commit or stash them first", p.Dir)
	}
	if _, err := git(p.Dir, "merge", "--no-ff", "-m", "Merge project: "+p.Name, p.integration()); err != nil {
		git(p.Dir, "merge", "--abort")
		return p, fmt.Errorf("%w (ask the manager to bring %s into the integration branch)", err, p.Base)
	}
	p, err = o.update(id, func(p *Project) error {
		p.Status = ProjectDone
		p.log("Merged", "into "+p.Base)
		return nil
	})
	if err == nil {
		o.killAll(p)
		o.cleanup(p, false)
	}
	return p, err
}

func (o *orchestrator) remove(id string) error {
	p, err := o.ps.get(id)
	if err != nil {
		return err
	}
	if !p.finished() {
		return errors.New("cancel the project first")
	}
	if _, busy := o.gates.Load(id); busy {
		return errors.New("a check is still running; try again when it has ended")
	}
	o.cleanup(p, true)
	if err := o.ps.remove(id); err != nil {
		return err
	}
	o.ctl.store.poke()
	return nil
}

func (o *orchestrator) routes(mux *http.ServeMux, remote bool) {
	list := func(w http.ResponseWriter) {
		ps := o.ps.snapshot()
		for i := range ps { // the tokens stay on the server
			ps[i].Token = ""
			for _, t := range ps[i].Tasks {
				t.Token, t.ReviewToken = "", ""
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"projects": ps})
	}
	mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) { list(w) })
	if remote {
		return
	}
	reply := func(w http.ResponseWriter, err error) {
		switch {
		case errors.Is(err, errNoProject):
			fail(w, http.StatusNotFound, err)
		case err != nil:
			fail(w, http.StatusConflict, err)
		default:
			list(w)
		}
	}
	mux.HandleFunc("POST /api/projects", func(w http.ResponseWriter, r *http.Request) {
		var req projectRequest
		if err := readJSON(r, &req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		_, err := o.create(req)
		reply(w, err)
	})
	mux.HandleFunc("POST /api/projects/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Rev int `json:"rev"`
		}
		if err := readJSON(r, &req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		_, err := o.approve(r.PathValue("id"), req.Rev)
		reply(w, err)
	})
	mux.HandleFunc("POST /api/projects/{id}/limit", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MaxParallel int `json:"max_parallel"`
		}
		if err := readJSON(r, &req); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		_, err := o.update(r.PathValue("id"), func(p *Project) error { return p.setLimit(req.MaxParallel) })
		reply(w, err)
	})
	for name, fn := range map[string]func(string) (Project, error){
		"manager": o.startManager, "cancel": o.cancel, "merge": o.mergeIntoBase,
		"pause": o.pause, "resume": o.resume,
	} {
		mux.HandleFunc("POST /api/projects/{id}/"+name, func(w http.ResponseWriter, r *http.Request) {
			_, err := fn(r.PathValue("id"))
			reply(w, err)
		})
	}
	mux.HandleFunc("DELETE /api/projects/{id}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, o.remove(r.PathValue("id")))
	})
	mux.HandleFunc("POST /agent/{command}", o.handleAgent)
}

// ---- running agents ----

// instructions fills in an embedded role description.
func (o *orchestrator) instructions(file string, vars map[string]string) (string, error) {
	b, err := agentFS.ReadFile("agents/" + file + ".md")
	if err != nil {
		return "", err
	}
	s := string(b)
	for k, v := range vars {
		s = strings.ReplaceAll(s, "{{"+k+"}}", v)
	}
	return strings.ReplaceAll(s, "{{exe}}", o.exe), nil
}

// launch starts an agent in the project directory called name. The
// instructions go through a file because tmux limits the command length.
func (o *orchestrator) launch(p Project, name, instructions, token, label, prompt string, args []string) (string, error) {
	file := o.path(p, name+".prompt.md")
	if err := os.WriteFile(file, []byte(instructions), 0o600); err != nil {
		return "", err
	}
	args = append(args, "--permission-mode", "auto", "--append-system-prompt-file", file,
		"--allowedTools=Bash("+o.exe+" agent *)")
	sess, err := o.ctl.launch(launchOptions{
		dir: o.path(p, name), name: p.ID + "-" + name, prompt: prompt, args: args,
		env:  []string{"TONBERRY_ADDR=" + o.addr, "TONBERRY_AGENT_TOKEN=" + token},
		note: label, project: p.ID,
	})
	if err != nil {
		return "", err
	}
	return sess.TmuxSession, nil
}

// workerArgs splits the extra arguments of the working agents and adds the
// default model unless they name one.
func workerArgs(extra string) []string {
	args := strings.Fields(extra)
	for _, a := range args {
		if a == "--model" || strings.HasPrefix(a, "--model=") {
			return args
		}
	}
	return append([]string{"--model", defaultWorkerModel}, args...)
}

// startTask starts the agent of a pending task, creating its worktree if this
// is the first time.
func (o *orchestrator) startTask(p Project, t ProjectTask) error {
	branch, dir := p.taskBranch(t.ID), o.path(p, t.ID)
	if _, err := os.Stat(dir); err != nil {
		args := []string{"worktree", "add", dir, branch}
		if _, err := git(p.Dir, "rev-parse", "--verify", "refs/heads/"+branch); err != nil {
			args = []string{"worktree", "add", "--no-track", "-b", branch, dir, p.integration()}
		}
		if _, err := git(p.Dir, args...); err != nil {
			return err
		}
	}
	role, err := agentFS.ReadFile("agents/" + t.Role + ".md")
	if err != nil {
		return err
	}
	text, err := o.instructions("worker", map[string]string{"role": t.Role, "branch": branch, "role_text": strings.TrimSpace(string(role))})
	if err != nil {
		return err
	}
	token, err := newToken()
	if err != nil {
		return err
	}
	// Set before the launch, so that the agent's first call is accepted.
	if _, err := o.update(p.ID, func(p *Project) error {
		x := p.task(t.ID)
		if p.Status != ProjectRunning || p.Paused || x == nil || x.Status != PTaskPending {
			return errors.New("the task is no longer pending")
		}
		x.Status, x.Token, x.Tmux, x.Nudges = PTaskRunning, token, "", 0
		x.Launches++
		p.log("Started", t.ID+" ("+t.Role+") "+t.Title)
		return nil
	}); err != nil {
		return err
	}
	prompt := "Run `" + o.exe + " agent status` and do your task."
	if t.Launches > 0 {
		prompt += " An earlier agent worked on it in this worktree; look at git log and git status to see how far it got."
	}
	args := append(workerArgs(p.WorkerArgs), "--disallowedTools=AskUserQuestion,EnterPlanMode,EnterWorktree")
	name, err := o.launch(p, t.ID, text, token, t.ID+" "+t.Role+": "+t.Title, prompt, args)
	if err != nil {
		return err
	}
	if _, err := o.update(p.ID, func(p *Project) error {
		x := p.task(t.ID)
		if p.finished() || x.Token != token {
			return errors.New("the task is no longer running")
		}
		x.Tmux = name
		return nil
	}); err != nil { // canceled or paused during the launch
		o.kill(name)
	}
	return nil
}

func (o *orchestrator) run(ctx context.Context) {
	tick := time.NewTicker(projectTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			for _, p := range o.ps.snapshot() {
				if !p.finished() && !p.Paused {
					o.step(ctx, p)
				}
			}
		}
	}
}

// step advances one project: it looks after the running agents, starts the
// gate and new tasks, and delivers messages.
func (o *orchestrator) step(ctx context.Context, p Project) {
	for _, t := range p.Tasks {
		switch { // without a tmux session if the server died during the launch
		case t.Status == PTaskRunning:
			o.watch(p, *t)
		case t.Status == PTaskReviewing && t.ReviewToken != "":
			o.watchReview(p, *t)
		case t.Status == PTaskReviewing:
			if err := o.startReview(p, *t); err != nil {
				log.Printf("project %s: review %s: %v", p.ID, t.ID, err)
				o.updateReview(p, *t, func(p *Project, t *ProjectTask) {
					p.block(t, "its reviewer could not be started: "+err.Error())
				})
			}
		}
	}
	for _, t := range p.Tasks {
		if t.Status != PTaskChecking {
			continue
		}
		gctx, cancel := context.WithCancel(ctx)
		if _, busy := o.gates.LoadOrStore(p.ID, cancel); busy {
			cancel()
			break
		}
		go func() {
			defer cancel()
			defer o.gates.Delete(p.ID)
			// A pause from before the gate was stored could not cancel it.
			if cur, err := o.ps.get(p.ID); err == nil && !cur.Paused {
				o.gate(gctx, p, *t)
			}
		}()
		break
	}
	for {
		cur, err := o.ps.get(p.ID)
		if err != nil {
			return
		}
		t := cur.nextTask()
		if t == nil {
			break
		}
		if err := o.startTask(cur, *t); err != nil {
			log.Printf("project %s: start %s: %v", p.ID, t.ID, err)
			o.update(p.ID, func(p *Project) error {
				x := p.task(t.ID)
				if p.Paused || x.Status != PTaskPending && x.Status != PTaskRunning {
					return errors.New("no longer active")
				}
				p.block(x, "its agent could not be started: "+err.Error())
				return nil
			})
		}
	}
	unchanged := errors.New("unchanged")
	o.update(p.ID, func(p *Project) error {
		if !p.checkIdle() {
			return unchanged
		}
		return nil
	})
	if cur, err := o.ps.get(p.ID); err == nil {
		o.deliverToManager(cur)
	}
	o.keepManager(p.ID)
}

// watch looks after the session of a running task.
func (o *orchestrator) watch(p Project, t ProjectTask) {
	change := func(fn func(p *Project, t *ProjectTask)) {
		o.update(p.ID, func(p *Project) error {
			x := p.task(t.ID)
			if x == nil || x.Status != PTaskRunning || x.Tmux != t.Tmux {
				return errors.New("changed meanwhile")
			}
			fn(p, x)
			return nil
		})
	}
	s, ok := o.ctl.store.byTmuxSession(t.Tmux)
	if !ok || s.Status == StatusEnded {
		change(func(p *Project, t *ProjectTask) { p.block(t, "its session ended before it reported a result") })
		return
	}
	if len(t.Outbox) > 0 {
		if o.deliver(s, t.Outbox) {
			change(func(_ *Project, x *ProjectTask) { x.Outbox = x.Outbox[len(t.Outbox):] })
		}
		return
	}
	if s.Status != StatusInput || time.Since(s.StatusSince) < idleBeforeNudge {
		return
	}
	if t.Nudges >= maxNudges {
		change(func(p *Project, t *ProjectTask) {
			p.block(t, "its agent stopped without reporting `done` or `blocked`")
		})
		return
	}
	change(func(_ *Project, t *ProjectTask) {
		t.Nudges++
		t.Outbox = append(t.Outbox, "You stopped without reporting. Continue the task, or call `"+o.exe+" agent done` or `"+o.exe+" agent blocked`.")
	})
}

// ---- reviews ----

// reviewName is the directory of a task's reviewer. No task ID contains a "-".
func reviewName(task string) string { return task + "-review" }

// updateReview changes a task whose review is still the one in t.
func (o *orchestrator) updateReview(p Project, t ProjectTask, fn func(p *Project, t *ProjectTask)) (Project, error) {
	return o.update(p.ID, func(p *Project) error {
		x := p.task(t.ID)
		if p.finished() || p.Paused || x == nil || x.Status != PTaskReviewing || x.Commit != t.Commit {
			return errors.New("the review is no longer needed")
		}
		fn(p, x)
		return nil
	})
}

// startReview starts a new agent, which knows nothing of the developer's
// session, on a checkout of the merge that the gate has checked.
func (o *orchestrator) startReview(p Project, t ProjectTask) error {
	name := reviewName(t.ID)
	dir := o.path(p, name)
	if err := o.dropWorktree(p, name); err != nil {
		return err
	}
	_, merge, _ := strings.Cut(t.Checked, " ")
	if _, err := git(p.Dir, "worktree", "add", "--detach", dir, merge); err != nil {
		return err
	}
	text, err := o.instructions("review", nil)
	if err != nil {
		return err
	}
	token, err := newToken()
	if err != nil {
		return err
	}
	// Set before the launch, so that the agent's first call is accepted.
	if _, err := o.updateReview(p, t, func(p *Project, t *ProjectTask) {
		t.ReviewToken, t.ReviewTmux, t.Nudges = token, "", 0
		p.log("Review", t.ID+" started")
	}); err != nil {
		return err
	}
	args := append(workerArgs(p.WorkerArgs), "--disallowedTools=Edit,Write,NotebookEdit,AskUserQuestion,EnterPlanMode,EnterWorktree")
	tmux, err := o.launch(p, name, text, token, t.ID+" review: "+t.Title, "Run `"+o.exe+" agent status` and review the change.", args)
	if err != nil {
		return err
	}
	if _, err := o.update(p.ID, func(p *Project) error {
		x := p.task(t.ID)
		if p.finished() || x.ReviewToken != token {
			return errors.New("the review is no longer needed")
		}
		x.ReviewTmux = tmux
		return nil
	}); err != nil { // canceled, or already decided, during the launch
		o.kill(tmux)
	}
	return nil
}

// watchReview looks after the session of a reviewer.
func (o *orchestrator) watchReview(p Project, t ProjectTask) {
	block := func(why string) {
		o.updateReview(p, t, func(p *Project, x *ProjectTask) {
			if x.ReviewToken != t.ReviewToken { // paused and resumed meanwhile
				return
			}
			p.block(x, why+"\n`retry` starts a new reviewer; `message` sends the task back to its developer instead.")
		})
	}
	s, ok := o.ctl.store.byTmuxSession(t.ReviewTmux)
	switch {
	case !ok || s.Status == StatusEnded:
		block("its reviewer's session ended without a verdict")
	case s.Status != StatusInput || time.Since(s.StatusSince) < idleBeforeNudge:
	case t.Nudges >= maxNudges:
		block("its reviewer stopped without a verdict")
	case o.deliver(s, []string{"You stopped without a verdict. Finish the review and call `" + o.exe + " agent approve` or `" + o.exe + " agent changes`."}):
		o.updateReview(p, t, func(_ *Project, t *ProjectTask) { t.Nudges++ })
	}
}

func (o *orchestrator) dropWorktree(p Project, name string) error {
	if _, err := os.Stat(o.path(p, name)); err != nil {
		return nil
	}
	_, err := git(p.Dir, "worktree", "remove", "--force", o.path(p, name))
	return err
}

func (o *orchestrator) deliverToManager(p Project) {
	if len(p.Inbox) == 0 {
		return
	}
	s, ok := o.ctl.store.byTmuxSession(p.ManagerTmux)
	if !ok || !o.deliver(s, p.Inbox) {
		return
	}
	o.update(p.ID, func(cur *Project) error {
		cur.Inbox = cur.Inbox[len(p.Inbox):]
		return nil
	})
}

// deliver types messages into a session that is waiting for its next
// instruction. It never interrupts: in a permission dialog the Enter would
// answer the dialog.
func (o *orchestrator) deliver(s Session, msgs []string) bool {
	if s.TmuxPane == "" || s.Status != StatusInput || time.Since(s.StatusSince) < settleBeforeMsg {
		return false
	}
	// Do not submit what someone is typing in an attached terminal.
	screen, err := tmuxOutput(s.TmuxSocket, nil, "capture-pane", "-p", "-e", "-t", s.TmuxPane)
	if err != nil || hasDraft(screen) {
		return false
	}
	if err := sendText(s, "[tonberry-king] "+strings.Join(msgs, "\n\n[tonberry-king] "), true); err != nil {
		log.Printf("message to %s: %v", s.TmuxSession, err)
		return false
	}
	o.ctl.store.logEvent(s.ID, "ProjectMessage", truncate(msgs[0], 120))
	return true
}

// hasDraft reports whether the input box holds typed text (unlike a
// suggestion, it has no styling; see parseSuggestion).
func hasDraft(styled string) bool {
	const prompt = "❯\u00a0"
	i := strings.LastIndex(styled, prompt)
	if i < 0 {
		return false
	}
	rest, _, _ := strings.Cut(styled[i+len(prompt):], "\n")
	return strings.TrimSpace(rest) != "" && !strings.HasPrefix(rest, "\x1b[")
}

// ---- the gate ----

// gate merges a finished task with the integration branch in a separate
// worktree and runs the check there. Only if that passes does the integration
// branch move. There is one gate per project, so each result is checked
// together with everything merged before it. The work of a developer goes
// through a review after the check, and then through the gate again, because
// the integration branch may have moved during the review.
func (o *orchestrator) gate(ctx context.Context, p Project, t ProjectTask) {
	merged, problem, err := o.tryMerge(ctx, p, t)
	if ctx.Err() != nil {
		return // shutting down or paused; the task is still "checking" and runs again
	}
	cur, uerr := o.update(p.ID, func(p *Project) error {
		x := p.task(t.ID)
		if p.finished() || p.Paused || x == nil || x.Status != PTaskChecking || x.Commit != t.Commit {
			return errors.New("changed meanwhile")
		}
		switch {
		case err != nil: // not the agent's fault
			p.block(x, "the gate could not run: "+err.Error())
			return nil
		case problem != "":
			x.Failures++
			x.Problem = problem
			p.log("Sent back", fmt.Sprintf("%s (failure %d): %s", x.ID, x.Failures, problem))
			if x.Failures >= maxGateFailures {
				p.block(x, fmt.Sprintf("it failed the gate %d times. Last result:\n%s", x.Failures, problem))
				return nil
			}
			x.Status, x.Nudges = PTaskRunning, 0
			x.Outbox = append(x.Outbox, problem+"\n\nFix the cause, commit, and call `"+o.exe+" agent done` again.")
			return nil
		}
		if merged != "" && x.Role == RoleDevelop && !x.Approved {
			x.Status, x.Problem, x.Checked = PTaskReviewing, "", merged
			x.endReview()
			x.InReview = true
			return nil
		}
		// Under the lock, so that a task canceled meanwhile is not merged.
		if merged != "" {
			old, sha, _ := strings.Cut(merged, " ")
			if _, err := git(p.Dir, "update-ref", "refs/heads/"+p.integration(), sha, old); err != nil {
				p.block(x, "the gate could not update the integration branch: "+err.Error())
				return nil
			}
		}
		x.Status, x.Problem, x.Token = PTaskMerged, "", ""
		what := "merged"
		if merged == "" {
			what = "finished without changes"
		}
		p.log("Merged", x.ID+" "+what)
		review := ""
		if x.Approved {
			review = "\n\n" + truncate(x.Review, 3000)
		}
		p.notify("%s (%s, %s) %s. Report:\n%s%s", x.ID, x.Role, x.Title, what, truncate(x.Report, 6000), review)
		return nil
	})
	if uerr != nil || cur.task(t.ID).Status != PTaskMerged {
		return
	}
	o.kill(t.Tmux)
	for _, name := range []string{t.ID, reviewName(t.ID)} {
		if err := o.dropWorktree(p, name); err != nil {
			log.Printf("project %s: %v", p.ID, err)
		}
	}
	if _, err := git(o.path(p, "manager"), "checkout", "--detach", p.integration()); err != nil {
		log.Printf("project %s: refresh the manager's checkout: %v", p.ID, err)
	}
}

// tryMerge returns "<old> <new>" commits of the integration branch ("" if the
// task has no changes), or the problem the task's agent has to fix.
func (o *orchestrator) tryMerge(ctx context.Context, p Project, t ProjectTask) (merged, problem string, err error) {
	dir := o.path(p, "gate")
	old, err := git(p.Dir, "rev-parse", "--verify", "refs/heads/"+p.integration())
	if err != nil {
		return "", "", err
	}
	if _, err := git(p.Dir, "merge-base", "--is-ancestor", t.Commit, old); err == nil {
		return "", "", nil
	}
	// Nothing was merged since this very merge was checked.
	if t.Approved && strings.HasPrefix(t.Checked, old+" ") {
		return t.Checked, "", nil
	}
	// Ignored files (dependencies, build caches) stay, to make the check faster.
	for _, args := range [][]string{{"reset", "--hard"}, {"checkout", "--detach", "-f", old}, {"clean", "-fd"}} {
		if _, err := git(dir, args...); err != nil {
			return "", "", err
		}
	}
	if out, err := git(dir, "merge", "--no-ff", "-m", "Merge "+t.ID+": "+t.Title, t.Commit); err != nil {
		conflicts, _ := git(dir, "diff", "--name-only", "--diff-filter=U")
		git(dir, "merge", "--abort")
		if conflicts == "" {
			return "", "", errors.New(out)
		}
		return "", "Your branch conflicts with work merged meanwhile, in:\n" + conflicts +
			"\nRun `git merge " + p.integration() + "` in your worktree and resolve the conflicts, keeping the intent of both sides.", nil
	}
	sha, err := git(dir, "rev-parse", "HEAD")
	if err != nil {
		return "", "", err
	}
	if p.Check != "" {
		if problem, err := o.check(ctx, p, t, dir); problem != "" || err != nil {
			return "", problem, err
		}
	}
	return old + " " + sha, "", nil
}

// check runs the project's check command under the sessions' memory limit.
func (o *orchestrator) check(ctx context.Context, p Project, t ProjectTask, dir string) (problem string, err error) {
	ctx, cancel := context.WithTimeout(ctx, gateTimeout)
	defer cancel()
	args := append(append([]string{}, o.ctl.limit...), "sh", "-c", p.Check)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second

	logPath := o.path(p, t.ID+".check.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	cmd.Stdout, cmd.Stderr = f, f
	runErr := cmd.Run()
	if runErr == nil {
		return "", nil
	}
	var exit *exec.ExitError
	if !errors.As(runErr, &exit) && ctx.Err() == nil {
		return "", runErr
	}
	why := runErr.Error()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		why = fmt.Sprintf("no result within %s", gateTimeout)
	}
	out := bytes.Join(tailLines(logPath, maxGateOutput), []byte("\n"))
	return fmt.Sprintf("The check `%s` failed after merging your branch with the integration branch (%s). To reproduce it, run `git merge %s` first. Full output: %s\nEnd of the output:\n%s",
		p.Check, why, p.integration(), logPath, strings.ToValidUTF8(string(out), "")), nil
}
