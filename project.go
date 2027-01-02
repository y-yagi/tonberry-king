package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// A project is a larger piece of development done by several agents. A manager
// agent splits the goal into tasks; after a human has approved the plan, the
// server runs each task as its own agent session in its own git worktree and
// merges the results into the project's integration branch once they pass the
// gate (see orchestrator.go). A human decides whether the integration branch
// goes into the base branch.

const (
	ProjectPlanning = "planning" // the manager is working out the plan
	ProjectApproval = "approval" // a plan is waiting for the human
	ProjectRunning  = "running"
	ProjectReview   = "review" // the manager says the goal is met; waiting for the human
	ProjectDone     = "done"   // merged into the base branch
	ProjectCanceled = "canceled"

	PTaskPending   = "pending"
	PTaskRunning   = "running"
	PTaskChecking  = "checking"  // reported as done; in (or waiting for) the gate
	PTaskReviewing = "reviewing" // passed the check; a fresh agent reviews it
	PTaskBlocked   = "blocked"   // needs the manager
	PTaskMerged    = "merged"
	PTaskCanceled  = "canceled"

	RoleDesign  = "design"
	RoleDevelop = "develop"
	RoleTest    = "test"

	maxProjectTasks    = 100 // bounds a manager that keeps adding tasks
	maxProjectParallel = 8
	defaultMaxParallel = 4
	defaultParallel    = 2 // unless the manager decides otherwise
	maxProjectLog      = 200
)

// ProjectTask is one bounded piece of work for one agent.
type ProjectTask struct {
	ID       string   `json:"id"`
	Role     string   `json:"role"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Deps     []string `json:"deps,omitempty"`
	Status   string   `json:"status"`
	Tmux     string   `json:"tmux,omitempty"` // tmux session of its agent
	Token    string   `json:"token,omitempty"`
	Commit   string   `json:"commit,omitempty"` // what the agent reported as done
	Report   string   `json:"report,omitempty"`
	Problem  string   `json:"problem,omitempty"`  // why it is blocked or was sent back
	Failures int      `json:"failures,omitempty"` // gate failures since the manager last stepped in
	Nudges   int      `json:"nudges,omitempty"`
	Launches int      `json:"launches,omitempty"`
	Outbox   []string `json:"outbox,omitempty"` // messages waiting to be typed into its session

	// The review of a develop task. Each round has its own agent session.
	InReview    bool   `json:"in_review,omitempty"` // no verdict yet; stays set if the review itself gets blocked
	ReviewTmux  string `json:"review_tmux,omitempty"`
	ReviewToken string `json:"review_token,omitempty"`
	Review      string `json:"review,omitempty"`   // the last verdict
	Rejected    int    `json:"rejected,omitempty"` // reviews that asked for changes since the manager last stepped in
	Approved    bool   `json:"approved,omitempty"` // Commit may be merged
	Checked     string `json:"checked,omitempty"`  // "<old> <new>" from the gate that Commit passed
}

type Project struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Goal        string         `json:"goal"`
	Dir         string         `json:"dir"`  // top of the user's working tree
	Base        string         `json:"base"` // branch the project started from
	Check       string         `json:"check"`
	MaxParallel int            `json:"max_parallel"`           // the user's limit
	Parallel    int            `json:"parallel,omitempty"`     // the manager's choice; 0 in projects from before it had one
	ParallelWhy string         `json:"parallel_why,omitempty"` // its reason
	WorkerArgs  string         `json:"worker_args,omitempty"`
	Status      string         `json:"status"`
	Paused      bool           `json:"paused,omitempty"`  // no agent runs until the user resumes it; Status is kept
	Summary     string         `json:"summary,omitempty"` // the manager's design summary
	PlanRev     int            `json:"plan_rev"`          // so that only the plan that was shown can be approved
	Report      string         `json:"report,omitempty"`  // the manager's final report
	Tasks       []*ProjectTask `json:"tasks"`
	ManagerTmux string         `json:"manager_tmux,omitempty"`
	Token       string         `json:"token,omitempty"` // the manager's
	Inbox       []string       `json:"inbox,omitempty"` // notices waiting to be typed into the manager's session
	Idle        bool           `json:"idle,omitempty"`  // the manager was told that nothing is running
	Log         []Event        `json:"log,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

func (p *Project) integration() string           { return "tonberry/" + p.ID + "/integration" }
func (p *Project) taskBranch(task string) string { return "tonberry/" + p.ID + "/" + task }
func (p *Project) finished() bool                { return p.Status == ProjectDone || p.Status == ProjectCanceled }

func (p *Project) task(id string) *ProjectTask {
	for _, t := range p.Tasks {
		if t.ID == id {
			return t
		}
	}
	return nil
}

func (p *Project) log(name, detail string) {
	p.Log = append(p.Log, Event{Time: time.Now(), Name: name, Detail: truncate(detail, 300)})
	if len(p.Log) > maxProjectLog {
		p.Log = p.Log[len(p.Log)-maxProjectLog:]
	}
}

func (p *Project) notify(format string, a ...any) {
	p.Inbox = append(p.Inbox, fmt.Sprintf(format, a...))
}

func (t *ProjectTask) active() bool {
	return t.Status == PTaskRunning || t.Status == PTaskChecking || t.Status == PTaskReviewing
}

// endReview forgets the running review, so that its agent is no longer accepted.
func (t *ProjectTask) endReview() { t.InReview, t.ReviewToken, t.ReviewTmux = false, "", "" }

// pause stops the project until resume and returns the tmux sessions to end.
// Work in progress stays in the worktrees: a running task becomes pending and
// gets a new agent later, a review starts over, and so does the gate.
func (p *Project) pause() ([]string, error) {
	if p.finished() {
		return nil, errors.New("the project has finished")
	}
	if p.Paused {
		return nil, errors.New("the project is already paused")
	}
	sessions := []string{p.ManagerTmux}
	p.Paused, p.ManagerTmux = true, ""
	for _, t := range p.Tasks {
		sessions = append(sessions, t.Tmux, t.ReviewTmux)
		switch t.Status {
		case PTaskRunning: // keeps Problem and Outbox for the next agent
			t.Status, t.Token, t.Tmux = PTaskPending, "", ""
		case PTaskReviewing:
			t.ReviewToken, t.ReviewTmux = "", ""
		}
	}
	p.log("Paused", "")
	return sessions, nil
}

// block stops a task until the manager deals with it.
func (p *Project) block(t *ProjectTask, why string) {
	t.Status, t.Problem = PTaskBlocked, why
	p.log("Blocked", t.ID+": "+why)
	p.notify("%s (%s) is blocked: %s\nUse `message`, `retry`, `update` or `cancel` on it.", t.ID, t.Title, truncate(why, 4000))
}

func (p *Project) depsMerged(t *ProjectTask) bool {
	for _, d := range t.Deps {
		if x := p.task(d); x == nil || x.Status != PTaskMerged {
			return false
		}
	}
	return true
}

// parallel is how many tasks may be active at once.
func (p *Project) parallel() int {
	if p.Parallel == 0 {
		return p.MaxParallel
	}
	return min(p.Parallel, p.MaxParallel)
}

// setParallel records the manager's choice, which has to respect the user's
// limit. Agents that are already at work go on when it is lowered.
func (p *Project) setParallel(n int, why string) error {
	if n < 1 || n > p.MaxParallel {
		return fmt.Errorf("parallel must be between 1 and %d, the user's limit", p.MaxParallel)
	}
	p.Parallel, p.ParallelWhy = n, strings.TrimSpace(why)
	return nil
}

// setLimit changes the user's limit. The manager is told, because a higher
// limit has no effect until it makes use of it.
func (p *Project) setLimit(n int) error {
	if p.finished() {
		return errors.New("the project has finished")
	}
	if err := checkLimit(n); err != nil {
		return err
	}
	if n == p.MaxParallel {
		return nil
	}
	if p.Parallel == 0 { // keep an old project from growing by itself
		p.Parallel = p.MaxParallel
	}
	p.MaxParallel = n
	p.log("Limit", fmt.Sprintf("at most %d agents at once", n))
	p.notify("The user changed the limit of agents working at once to %d. Now up to %d work at once. Change that only if the tasks call for it.", n, p.parallel())
	return nil
}

func checkLimit(n int) error {
	if n < 1 || n > maxProjectParallel {
		return fmt.Errorf("the limit of parallel agents must be between 1 and %d", maxProjectParallel)
	}
	return nil
}

// nextTask returns a task that can start now, or nil.
func (p *Project) nextTask() *ProjectTask {
	if p.Status != ProjectRunning || p.Paused {
		return nil
	}
	n := 0
	for _, t := range p.Tasks {
		if t.active() {
			n++
		}
	}
	if n >= p.parallel() {
		return nil
	}
	for _, t := range p.Tasks {
		if t.Status == PTaskPending && p.depsMerged(t) {
			return t
		}
	}
	return nil
}

// checkIdle tells the manager once when nothing runs and nothing can start, so
// that a project does not silently come to rest.
func (p *Project) checkIdle() bool {
	if p.Paused {
		return false
	}
	busy := p.Status != ProjectRunning || p.nextTask() != nil || slices.ContainsFunc(p.Tasks, (*ProjectTask).active)
	if busy {
		changed := p.Idle
		p.Idle = false
		return changed
	}
	if p.Idle {
		return false
	}
	p.Idle = true
	var open []string
	for _, t := range p.Tasks {
		if t.Status == PTaskPending || t.Status == PTaskBlocked {
			open = append(open, t.ID+" ("+t.Status+")")
		}
	}
	if len(open) > 0 {
		p.notify("No task is running and none can start. Still open: %s. Resolve them.", strings.Join(open, ", "))
	} else {
		p.notify("All tasks have finished. Compare the integration branch with the goal, then `add` what is missing or call `complete`.")
	}
	return true
}

// taskSpec is a task as the manager writes it.
type taskSpec struct {
	ID    string   `json:"id"`
	Role  string   `json:"role"`
	Title string   `json:"title"`
	Body  string   `json:"body"`
	Deps  []string `json:"deps"`
}

// addTasks validates specs and appends them. IDs are optional; deps may refer
// to existing tasks and to other tasks in specs.
func (p *Project) addTasks(specs []taskSpec) error {
	if len(specs) == 0 {
		return errors.New("no tasks given")
	}
	if len(p.Tasks)+len(specs) > maxProjectTasks {
		return fmt.Errorf("a project can have at most %d tasks", maxProjectTasks)
	}
	all := slices.Clone(p.Tasks)
	next := len(all) + 1
	for _, s := range specs {
		t := &ProjectTask{ID: s.ID, Role: s.Role, Title: strings.TrimSpace(s.Title), Body: strings.TrimSpace(s.Body), Deps: s.Deps, Status: PTaskPending}
		if t.ID == "" {
			for slices.ContainsFunc(all, func(x *ProjectTask) bool { return x.ID == fmt.Sprintf("t%d", next) }) {
				next++
			}
			t.ID = fmt.Sprintf("t%d", next)
		}
		// The ID becomes a branch and a directory name; "manager", "gate" and
		// "integration" are taken.
		if len(t.ID) > 20 || !taskIDRe.MatchString(t.ID) {
			return fmt.Errorf("task id %q must look like t1", t.ID)
		}
		if slices.ContainsFunc(all, func(x *ProjectTask) bool { return x.ID == t.ID }) {
			return fmt.Errorf("task id %s is used twice", t.ID)
		}
		if t.Role != RoleDesign && t.Role != RoleDevelop && t.Role != RoleTest {
			return fmt.Errorf("%s: role must be design, develop or test", t.ID)
		}
		if t.Title == "" || t.Body == "" {
			return fmt.Errorf("%s: title and body are required", t.ID)
		}
		all = append(all, t)
	}
	if err := checkDeps(all); err != nil {
		return err
	}
	p.Tasks = all
	return nil
}

func checkDeps(tasks []*ProjectTask) error {
	byID := map[string]*ProjectTask{}
	for _, t := range tasks {
		byID[t.ID] = t
	}
	const visiting, visited = 1, 2
	state := map[string]int{}
	var visit func(t *ProjectTask) error
	visit = func(t *ProjectTask) error {
		switch state[t.ID] {
		case visiting:
			return fmt.Errorf("the dependencies of %s form a cycle", t.ID)
		case visited:
			return nil
		}
		state[t.ID] = visiting
		for _, d := range t.Deps {
			dep, ok := byID[d]
			if !ok {
				return fmt.Errorf("%s depends on %s, which does not exist", t.ID, d)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[t.ID] = visited
		return nil
	}
	for _, t := range tasks {
		if err := visit(t); err != nil {
			return err
		}
	}
	return nil
}

// projectStore keeps the projects in a JSON file next to the session state.
type projectStore struct {
	path     string
	mu       sync.Mutex
	projects []*Project // oldest first
}

// newProjectStore loads the projects. A file that cannot be read is an error:
// starting empty would overwrite it.
func newProjectStore(path string) (*projectStore, error) {
	ps := &projectStore{path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ps, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &ps.projects); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return ps, nil
}

// save writes the list atomically. Caller holds mu.
func (ps *projectStore) save() error {
	b, err := json.MarshalIndent(ps.projects, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(ps.path), 0o700); err != nil {
		return err
	}
	tmp := ps.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, ps.path)
}

func (p *Project) clone() Project {
	c := *p
	c.Tasks = make([]*ProjectTask, len(p.Tasks))
	for i, t := range p.Tasks {
		x := *t
		x.Outbox = slices.Clone(t.Outbox)
		c.Tasks[i] = &x
	}
	c.Inbox, c.Log = slices.Clone(p.Inbox), slices.Clone(p.Log)
	return c
}

func (ps *projectStore) snapshot() []Project {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	out := make([]Project, 0, len(ps.projects))
	for _, p := range ps.projects {
		out = append(out, p.clone())
	}
	return out
}

var errNoProject = errors.New("project not found")

func (ps *projectStore) get(id string) (Project, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, p := range ps.projects {
		if p.ID == id {
			return p.clone(), nil
		}
	}
	return Project{}, errNoProject
}

func (ps *projectStore) add(p *Project) error {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.projects = append(ps.projects, p)
	return ps.save()
}

// update applies fn to the project under the lock and saves it. Nothing is
// changed when fn fails.
func (ps *projectStore) update(id string, fn func(p *Project) error) (Project, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for i, p := range ps.projects {
		if p.ID != id {
			continue
		}
		c := p.clone()
		if err := fn(&c); err != nil {
			return Project{}, err
		}
		c.UpdatedAt = time.Now()
		ps.projects[i] = &c
		return c.clone(), ps.save()
	}
	return Project{}, errNoProject
}

func (ps *projectStore) remove(id string) error {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.projects = slices.DeleteFunc(ps.projects, func(p *Project) bool { return p.ID == id })
	return ps.save()
}

// authenticate finds the project a token belongs to, and for a worker or a
// reviewer the task.
func (ps *projectStore) authenticate(token string) (p Project, task string, reviewer, ok bool) {
	if token == "" {
		return
	}
	same := func(t string) bool { return t != "" && subtle.ConstantTimeCompare([]byte(t), []byte(token)) == 1 }
	for _, x := range ps.snapshot() {
		if same(x.Token) {
			return x, "", false, true
		}
		for _, t := range x.Tasks {
			if same(t.Token) {
				return x, t.ID, false, true
			}
			if same(t.ReviewToken) {
				return x, t.ID, true, true
			}
		}
	}
	return
}
