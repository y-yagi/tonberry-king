package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// The agents of a project talk to the server with `tonberry-king agent`. Each
// session gets its own token in the environment, which tells the server who is
// calling: the manager, or the worker or reviewer of one task. That keeps the agents to
// their roles; it is not a sandbox, since they run as the user.

type agentRequest struct {
	Task  string `json:"task"`
	Input string `json:"input"`
}

// agentStdin lists the commands and whether they read stdin.
var agentStdin = map[string]bool{
	"status": false, "show": false, "retry": false, "cancel": false,
	"plan": true, "add": true, "parallel": true, "update": true, "message": true, "complete": true,
	"done": true, "blocked": true, "approve": true, "changes": true,
}

// runAgent implements `tonberry-king agent <command> [task]`.
func runAgent(args []string, in io.Reader, out io.Writer) error {
	token := os.Getenv("TONBERRY_AGENT_TOKEN")
	if token == "" {
		return errors.New("tonberry-king agent only works in the sessions of a project")
	}
	if len(args) == 0 {
		args = []string{"status"}
	}
	if len(args) == 1 && args[0] == "verification-guide" {
		b, err := skillFS.ReadFile("skills/" + verificationSkill + "/SKILL.md")
		if err != nil {
			return err
		}
		_, err = out.Write(b)
		return err
	}
	stdin, ok := agentStdin[args[0]]
	if !ok || len(args) > 2 {
		return errors.New("usage: tonberry-king agent status|show|plan|add|update|message|retry|cancel|parallel|complete|done|blocked|approve|changes|verification-guide [task or number]")
	}
	var req agentRequest
	if len(args) == 2 {
		req.Task = args[1]
	}
	if stdin {
		b, err := io.ReadAll(io.LimitReader(in, 900<<10))
		if err != nil {
			return err
		}
		if req.Input = strings.TrimSpace(string(b)); req.Input == "" {
			return fmt.Errorf("%s reads its input from stdin, which was empty", args[0])
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	r, err := http.NewRequest(http.MethodPost, "http://"+envOr("TONBERRY_ADDR", defaultAddr)+"/agent/"+args[0], bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("X-Tonberry-Agent", token)
	resp, err := (&http.Client{Timeout: time.Minute}).Do(r)
	if err != nil {
		return fmt.Errorf("the tonberry-king server cannot be reached; try again later: %w", err)
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return errors.New("error: " + strings.TrimSpace(string(text)))
	}
	_, err = out.Write(text)
	return err
}

func (o *orchestrator) handleAgent(w http.ResponseWriter, r *http.Request) {
	p, task, reviewer, ok := o.ps.authenticate(r.Header.Get("X-Tonberry-Agent"))
	if !ok {
		http.Error(w, "this session is not (or no longer) part of a project", http.StatusUnauthorized)
		return
	}
	var req agentRequest
	if err := readJSON(r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var text string
	var err error
	switch {
	case p.finished():
		err = errors.New("the project has finished; stop working")
	case p.Paused:
		err = errors.New("the user paused the project; stop working")
	case reviewer:
		text, err = o.reviewerCommand(p, task, r.PathValue("command"), req)
	case task != "":
		text, err = o.workerCommand(p, task, r.PathValue("command"), req)
	default:
		text, err = o.managerCommand(p, r.PathValue("command"), req)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, strings.TrimSpace(text))
}

// ---- manager ----

// planInput is what `agent plan` reads.
type planInput struct {
	Summary     string     `json:"summary"`
	Check       string     `json:"check"`
	Parallel    *int       `json:"parallel"`
	ParallelWhy string     `json:"parallel_why"`
	Tasks       []taskSpec `json:"tasks"`
}

func decodeStrict(s string, v any) error {
	d := json.NewDecoder(strings.NewReader(s))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func (o *orchestrator) managerCommand(p Project, command string, req agentRequest) (string, error) {
	// onTask changes the task named in the request.
	onTask := func(fn func(p *Project, t *ProjectTask) error) (Project, error) {
		return o.update(p.ID, func(p *Project) error {
			t := p.task(req.Task)
			if t == nil {
				return fmt.Errorf("no task %q", req.Task)
			}
			return fn(p, t)
		})
	}
	switch command {
	case "status":
		return managerStatus(p), nil

	case "show":
		t := p.task(req.Task)
		if t == nil {
			return "", fmt.Errorf("no task %q", req.Task)
		}
		return describeTask(p, *t), nil

	case "plan":
		var in planInput
		if err := decodeStrict(req.Input, &in); err != nil {
			return "", err
		}
		_, err := o.update(p.ID, func(p *Project) error {
			if p.Status != ProjectPlanning && p.Status != ProjectApproval {
				return errors.New("the plan is already approved; use add, update and cancel")
			}
			if strings.TrimSpace(in.Summary) == "" {
				return errors.New("summary is required")
			}
			n := min(defaultParallel, p.MaxParallel)
			if in.Parallel != nil {
				n = *in.Parallel
			}
			if err := p.setParallel(n, in.ParallelWhy); err != nil {
				return err
			}
			p.Tasks = nil
			if err := p.addTasks(in.Tasks); err != nil {
				return err
			}
			p.Summary = strings.TrimSpace(in.Summary)
			if c := strings.TrimSpace(in.Check); c != "" {
				p.Check = c // shown to the user with the plan
			}
			p.PlanRev++
			p.Status = ProjectApproval
			p.log("Plan", fmt.Sprintf("version %d, %d tasks", p.PlanRev, len(p.Tasks)))
			return nil
		})
		return "The plan was submitted. Give the user a short overview, then end your turn; they approve it in the dashboard.", err

	case "parallel":
		n, err := strconv.Atoi(req.Task)
		if err != nil {
			return "", errors.New("usage: parallel <number>, with the reason on stdin")
		}
		cur, err := o.update(p.ID, func(p *Project) error {
			if p.Status != ProjectRunning {
				return errors.New("no approved plan is running; before the approval, set it in the plan")
			}
			if err := p.setParallel(n, req.Input); err != nil {
				return err
			}
			p.log("Parallel", fmt.Sprintf("%d at once: %s", n, p.ParallelWhy))
			return nil
		})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Up to %d agents work at once from now on. Agents that are already at work are not stopped.", cur.parallel()), nil

	case "add":
		var in []taskSpec
		if err := decodeStrict(req.Input, &in); err != nil {
			return "", err
		}
		cur, err := o.update(p.ID, func(p *Project) error {
			if p.Status != ProjectRunning && p.Status != ProjectReview {
				return errors.New("the plan is not approved yet; submit it again with plan")
			}
			if err := p.addTasks(in); err != nil {
				return err
			}
			p.Status = ProjectRunning // the user may have asked for more during the review
			for _, t := range p.Tasks[len(p.Tasks)-len(in):] {
				p.log("Added", t.ID+" ("+t.Role+") "+t.Title)
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		return taskTable(cur), nil

	case "update":
		var in struct {
			Title *string   `json:"title"`
			Body  *string   `json:"body"`
			Deps  *[]string `json:"deps"`
		}
		if err := decodeStrict(req.Input, &in); err != nil {
			return "", err
		}
		_, err := onTask(func(p *Project, t *ProjectTask) error {
			if p.Status != ProjectRunning {
				return errors.New("the plan is not approved yet; submit it again with plan")
			}
			if t.Status != PTaskPending && t.Status != PTaskBlocked {
				return fmt.Errorf("%s is %s; use message instead", t.ID, t.Status)
			}
			if in.Title != nil {
				t.Title = strings.TrimSpace(*in.Title)
			}
			if in.Body != nil {
				t.Body = strings.TrimSpace(*in.Body)
			}
			if t.Title == "" || t.Body == "" {
				return errors.New("title and body must not be empty")
			}
			if in.Deps != nil {
				t.Deps = *in.Deps
			}
			p.log("Updated", t.ID)
			return checkDeps(p.Tasks)
		})
		return "Updated. A blocked task also needs `message` or `retry`.", err

	case "message":
		var reviewer string
		_, err := onTask(func(p *Project, t *ProjectTask) error {
			switch t.Status {
			case PTaskRunning:
			case PTaskBlocked: // if the review is blocked, the developer continues instead
				if !o.alive(t.Tmux) {
					return errors.New("its agent is gone; use retry (and update to change the instructions)")
				}
				reviewer = t.ReviewTmux
				t.endReview()
				t.Status, t.Problem, t.Failures, t.Rejected, t.Nudges = PTaskRunning, "", 0, 0, 0
			default:
				return fmt.Errorf("%s is %s", t.ID, t.Status)
			}
			t.Outbox = append(t.Outbox, "Message from the manager: "+req.Input)
			p.log("Message", t.ID+": "+req.Input)
			return nil
		})
		if err == nil {
			o.kill(reviewer)
		}
		return "The agent gets it at the end of its current turn.", err

	case "retry":
		var old string
		_, err := onTask(func(p *Project, t *ProjectTask) error {
			if t.Status != PTaskBlocked {
				return fmt.Errorf("%s is %s, not blocked", t.ID, t.Status)
			}
			p.log("Retry", t.ID)
			if t.InReview { // the work is done; only the review has to be repeated
				old = t.ReviewTmux
				t.Status, t.Problem, t.ReviewToken, t.ReviewTmux = PTaskReviewing, "", "", ""
				return nil
			}
			old = t.Tmux
			t.Status, t.Token, t.Problem, t.Failures, t.Rejected, t.Outbox = PTaskPending, "", "", 0, 0, nil
			return nil
		})
		if err != nil {
			return "", err
		}
		o.kill(old)
		return "A new agent starts as soon as there is a free slot.", nil

	case "cancel":
		var reviewer string
		cur, err := onTask(func(p *Project, t *ProjectTask) error {
			if t.Status == PTaskMerged || t.Status == PTaskCanceled {
				return fmt.Errorf("%s is already %s", t.ID, t.Status)
			}
			reviewer = t.ReviewTmux
			t.endReview()
			t.Status, t.Token, t.Outbox = PTaskCanceled, "", nil
			p.log("Canceled", t.ID)
			return nil
		})
		if err != nil {
			return "", err
		}
		o.kill(cur.task(req.Task).Tmux)
		o.kill(reviewer)
		text := "Canceled."
		for _, t := range cur.Tasks {
			for _, d := range t.Deps {
				if d == req.Task && t.Status == PTaskPending {
					text += "\n" + t.ID + " depends on it and will not start until you update its deps."
				}
			}
		}
		return text, nil

	case "complete":
		_, err := o.update(p.ID, func(p *Project) error {
			if p.Status != ProjectRunning {
				return errors.New("the project is not running")
			}
			for _, t := range p.Tasks {
				if t.Status != PTaskMerged && t.Status != PTaskCanceled {
					return fmt.Errorf("%s is still %s", t.ID, t.Status)
				}
			}
			p.Status, p.Report = ProjectReview, req.Input
			p.log("Complete", "waiting for the user's review")
			return nil
		})
		return "The user reviews the result now. If they want changes, use add.", err
	}
	return "", errors.New("the manager cannot use " + command)
}

func taskTable(p Project) string {
	var b strings.Builder
	for _, t := range p.Tasks {
		fmt.Fprintf(&b, "%-4s %-9s %-8s %s", t.ID, t.Status, t.Role, t.Title)
		if len(t.Deps) > 0 {
			fmt.Fprintf(&b, " (after %s)", strings.Join(t.Deps, ", "))
		}
		if t.Problem != "" {
			fmt.Fprintf(&b, "\n     problem: %s", truncate(t.Problem, 300))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

func managerStatus(p Project) string {
	next := map[string]string{
		ProjectPlanning: "Study the repository and submit a plan.",
		ProjectApproval: "The plan is waiting for the user's approval. Revise it if they ask for changes.",
		ProjectRunning:  "The server starts, checks and merges the tasks, and has the work of developers reviewed. Deal with blocked tasks; otherwise end your turn.",
		ProjectReview:   "The user is reviewing the result. Use add if they want changes.",
	}[p.Status]
	return fmt.Sprintf("Project: %s\nStatus: %s. %s\nRepository: %s (started from %s)\nIntegration branch: %s\nCheck command: %s\nAgents working at once: up to %d (the user's limit is %d)\n\n## Goal\n%s\n\n## Plan summary\n%s\n\n## Tasks\n%s",
		p.Name, p.Status, next, p.Dir, p.Base, p.integration(), orNone(p.Check), p.parallel(), p.MaxParallel, p.Goal, orNone(p.Summary), orNone(taskTable(p)))
}

func describeTask(p Project, t ProjectTask) string {
	return fmt.Sprintf("%s: %s\nRole: %s\nStatus: %s\nDepends on: %s\nBranch: %s\n\n## Instructions\n%s\n\n## Last problem\n%s\n\n## Report\n%s\n\n## Last review\n%s",
		t.ID, t.Title, t.Role, t.Status, orNone(strings.Join(t.Deps, ", ")), p.taskBranch(t.ID), t.Body, orNone(t.Problem), orNone(t.Report), orNone(t.Review))
}

// ---- workers ----

func (o *orchestrator) workerCommand(p Project, id, command string, req agentRequest) (string, error) {
	switch command {
	case "status":
		return workerStatus(p, *p.task(id)), nil
	case "blocked":
		_, err := o.update(p.ID, func(p *Project) error {
			t := p.task(id)
			if t.Status != PTaskRunning {
				return fmt.Errorf("the task is %s", t.Status)
			}
			p.block(t, req.Input)
			return nil
		})
		return "The manager was told. End your turn; you will get a message.", err
	case "done":
		return o.taskDone(p, id, req.Input)
	}
	return "", errors.New("only the manager can use " + command)
}

// taskDone hands the task's branch to the gate.
func (o *orchestrator) taskDone(p Project, id, report string) (string, error) {
	dir, branch := o.path(p, id), p.taskBranch(id)
	if cur, err := git(dir, "symbolic-ref", "--short", "HEAD"); err != nil || cur != branch {
		return "", fmt.Errorf("your worktree must be on the branch %s", branch)
	}
	st, err := git(dir, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if st != "" {
		return "", fmt.Errorf("there are uncommitted changes; commit them or remove them:\n%s", truncate(st, 2000))
	}
	commit, err := git(dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	var messages []string
	_, err = o.update(p.ID, func(p *Project) error {
		t := p.task(id)
		if t.Status != PTaskRunning {
			return fmt.Errorf("the task is %s", t.Status)
		}
		if len(t.Outbox) > 0 { // arrived during this turn; the agent has not seen them
			messages, t.Outbox = t.Outbox, nil
			return nil
		}
		t.Status, t.Commit, t.Report = PTaskChecking, commit, report
		t.Approved, t.Checked = false, ""
		p.log("Done", id+" goes to the gate")
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(messages) > 0 {
		return "Not done yet. These messages arrived while you were working; deal with them and call done again:\n\n" + strings.Join(messages, "\n\n"), nil
	}
	return "Handed over to the gate. End your turn; you get a message if something has to be fixed.", nil
}

func workerStatus(p Project, t ProjectTask) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Your task: %s %s\nRole: %s\nStatus: %s\nCheck command: %s\n\n%s\n", t.ID, t.Title, t.Role, t.Status, orNone(p.Check), t.Body)
	if t.Problem != "" {
		fmt.Fprintf(&b, "\n## Last problem\n%s\n", t.Problem)
	}
	if t.Review != "" {
		fmt.Fprintf(&b, "\n## Last review of this task\n%s\n", t.Review)
	}
	writeBackground(&b, p, t)
	return b.String()
}

func writeBackground(b *strings.Builder, p Project, t ProjectTask) {
	fmt.Fprintf(b, "\n# Background (not your task)\n\n## Goal of the project\n%s\n\n## Plan summary\n%s\n", p.Goal, p.Summary)
	for _, d := range t.Deps {
		if x := p.task(d); x != nil {
			fmt.Fprintf(b, "\n## Report of %s (%s: %s)\n%s\n", x.ID, x.Role, x.Title, orNone(x.Report))
		}
	}
}

// ---- reviewers ----

func (o *orchestrator) reviewerCommand(p Project, id, command string, req agentRequest) (string, error) {
	t := *p.task(id)
	switch command {
	case "status":
		return reviewStatus(p, t), nil
	case "blocked":
		_, err := o.updateReview(p, t, func(p *Project, t *ProjectTask) {
			p.block(t, "its reviewer cannot decide: "+req.Input+"\n`retry` starts a new reviewer; `message` sends the task back to its developer instead.")
		})
		return "The manager was told. End your turn.", err
	case "approve", "changes":
	default:
		return "", errors.New("a reviewer cannot use " + command)
	}
	_, err := o.updateReview(p, t, func(p *Project, t *ProjectTask) {
		t.endReview()
		if command == "approve" {
			t.Status, t.Approved, t.Review = PTaskChecking, true, "The reviewer approved the change:\n"+req.Input
			p.log("Approved", t.ID+" by its reviewer: "+req.Input)
			return
		}
		t.Rejected++
		t.Review = "The reviewer asked for changes:\n" + req.Input
		p.log("Changes", fmt.Sprintf("%s (review %d): %s", t.ID, t.Rejected, req.Input))
		t.Outbox = append(t.Outbox, t.Review+"\n\nFix these, commit, and call `"+o.exe+" agent done` again. If a finding is wrong, do not change the code for it; explain why in the report.")
		if t.Rejected >= maxRejections { // the findings wait in the outbox until the manager lets the task go on
			p.block(t, fmt.Sprintf("%d reviews in a row asked for changes. The last one:\n%s", t.Rejected, req.Input))
			return
		}
		t.Status, t.Problem, t.Nudges = PTaskRunning, t.Review, 0
	})
	if err != nil {
		return "", err
	}
	o.kill(t.ReviewTmux) // each round gets a fresh session
	return "Recorded. End your turn.", nil
}

func reviewStatus(p Project, t ProjectTask) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# The task under review: %s %s\nCheck command (passed): %s\nChange: git diff HEAD^1 HEAD\n\n## Instructions the developer got\n%s\n\n## Report of the developer\n%s\n",
		t.ID, t.Title, orNone(p.Check), t.Body, orNone(t.Report))
	if t.Review != "" {
		fmt.Fprintf(&b, "\n## Previous review, of an earlier version\n%s\n", t.Review)
	}
	writeBackground(&b, p, t)
	return b.String()
}
