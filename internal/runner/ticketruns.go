package runner

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/gitx"
	"github.com/gigovich/aigem/internal/llm"
	"github.com/gigovich/aigem/internal/tools"
	"github.com/gigovich/aigem/internal/uisession"
)

// runTmp is the worktree directory a run keeps its temporary files in; every repository's
// info/exclude ignores it, so the daemon's commit never takes them.
const runTmp = ".aigem/tmp"

const ticketRule = "Work in this worktree. Never install, deploy, restart or stop aigem or any other " +
	"service: a person does that after the merge. Do not use docker, podman or nerdctl. rm, git reset " +
	"--hard, git clean and other commands that delete files or discard work are refused. Put temporary files " +
	"under " + runTmp + "/, which git ignores, and leave them there. Delete a file the ticket asks to remove " +
	"with git rm. " +
	"When the work is complete, call ticket_done with a short Markdown summary. If you are stuck or need a " +
	"decision, stop without calling it and make your last message " +
	"only this, in Markdown:\n\n**Blocked:** <why, in one sentence>\n\n**To unblock:**\n" +
	"1. <what the person must do or decide>\n2. <next step, if any>\n\n" +
	"One short line per step, at most 5 steps. No logs, background or account of what you tried."

var ErrNoWorktree = errors.New("runner: no such worktree")

// startingRefusal refuses a ticket another Start holds, or whose last run is in a turn, so the
// dispatcher retries it later instead of blocking the ticket.
type startingRefusal struct{ *TicketRefusal }

func (e startingRefusal) Unwrap() error { return e.TicketRefusal }

// closeTurnsWait bounds how long Close waits for the deliveries it cancelled.
const closeTurnsWait = 30 * time.Second

// Worktree is one aigem/<ticket> branch in a project's repository. State is running while
// the ticket's run is live, merged once the branch is in main and its worktree gone, and kept
// otherwise.
type Worktree struct {
	Repo, Name, Path, Ticket, Run, State string
}

type TicketRunsConfig struct {
	Runs     *Runs
	Tickets  *Tickets
	Projects *Projects
	// Finished is told when a run leaves a ticket done or blocked, with the comment it wrote.
	Finished func(project string, v TicketView, reason string)
	// Planned is told when a planner run's ticket reaches review, with the comment it wrote.
	Planned func(project string, v TicketView, comment string)
	// Approved is told when a completed plan was auto-approved, with the plan_done summary.
	Approved func(project string, v TicketView, summary string)
	// Model is the model a run of role (config.RolePlanner, config.RoleImplementer) opens;
	// empty, or a nil Model, takes the daemon's default.
	Model func(role string) string
	// Vision reports whether the model a run opened (a "provider/id" ref) reads images.
	Vision func(ref string) bool
}

// TicketRuns drives tickets with autonomous runs: a worktree per ticket, a run inside it, and
// the decision taken at the end of each of its turns.
type TicketRuns struct {
	runs     *Runs
	tickets  *Tickets
	projects *Projects
	finished func(string, TicketView, string)
	planned  func(string, TicketView, string)
	approved func(string, TicketView, string)
	model    func(string) string
	vision   func(string) bool

	mu    sync.Mutex
	byRun map[string]*ticketRun
	// starting guards Start: git refuses a second new worktree, not a second run in a reused one.
	starting map[string]bool
	merging  map[string]*sync.Mutex
	closed   bool
	// turns counts the turn evaluations in flight, so Close can wait for them.
	turns sync.WaitGroup
}

// ticketRun is one live run on a ticket. mu serialises its turn ends with stop and delete;
// cancel stops a commit or a check in flight.
type ticketRun struct {
	project, ticket, run string
	// plan marks a planner run: its turn end sends the ticket to review.
	plan bool
	// reviewer is the role (config.RolePlanner or config.RoleImplementer) of a run reviewing a
	// review subticket; confirm marks a planner run deciding on the implementer's report.
	reviewer string
	confirm  bool
	verdict  atomic.Pointer[reviewVerdict]
	// fixes counts the fix subtickets the run filed.
	fixes atomic.Int32
	// profile is the capability profile the run was opened with. The record does not keep
	// it, so a resume restores what the run had and nothing more.
	profile string
	place   ticketPlace
	summary atomic.Pointer[string]
	ctx     context.Context
	cancel  context.CancelFunc

	mu   sync.Mutex
	gone bool
	// paused marks a run a person paused: its session is stopped but it keeps its
	// ticket, and a turn end arriving late from the interruption decides nothing.
	paused bool
	// gen counts the sessions the run has been driven under. A resume raises
	// it, so the follow of a session a pause closed - which can still deliver
	// its late turn end - finds its generation gone and decides nothing of the
	// resumed run.
	gen int
	// continues counts the automatic continues after an empty answer.
	continues int
}

func (tr *ticketRun) record(summary string) { tr.summary.Store(&summary) }

type ticketPlace struct{ dir, repo, main, worktree, branch string }

func NewTicketRuns(cfg TicketRunsConfig) *TicketRuns {
	t := &TicketRuns{
		runs: cfg.Runs, tickets: cfg.Tickets, projects: cfg.Projects, finished: cfg.Finished,
		planned: cfg.Planned, approved: cfg.Approved, model: cfg.Model, vision: cfg.Vision,
		byRun: map[string]*ticketRun{}, starting: map[string]bool{}, merging: map[string]*sync.Mutex{},
	}
	if t.finished == nil {
		t.finished = func(string, TicketView, string) {}
	}
	if t.planned == nil {
		t.planned = func(string, TicketView, string) {}
	}
	if t.approved == nil {
		t.approved = func(string, TicketView, string) {}
	}
	if t.model == nil {
		t.model = func(string) string { return "" }
	}
	if t.vision == nil {
		t.vision = func(string) bool { return false }
	}
	return t
}

// Start gives a runnable ticket its worktree - the one an earlier run left, or a new one - and
// an autonomous run inside it, and sends the ticket as the run's first message.
func (t *TicketRuns) Start(ctx context.Context, project, id string) (RunView, error) {
	key := project + "/" + id
	t.mu.Lock()
	switch {
	case t.closed:
		t.mu.Unlock()
		return RunView{}, ErrRunsClosed
	case t.starting[key]:
		t.mu.Unlock()
		return RunView{}, startingRefusal{&TicketRefusal{Reason: id + " is already starting"}}
	}
	t.starting[key] = true
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.starting, key)
		t.mu.Unlock()
	}()

	tk, err := t.tickets.Get(project, id)
	if err != nil {
		return RunView{}, err
	}
	switch {
	case tk.Status == TicketRunning:
		return RunView{}, refuse("%s is already running", id)
	case !tk.Runnable:
		return RunView{}, refuse("%s is not runnable", id)
	}
	// A run the ticket left live is closed for a new one that reads the ticket and its discussion;
	// one in the middle of a turn is refused until the turn ends.
	if n := len(tk.Runs); n > 0 {
		if v, err := t.runs.Get(tk.Runs[n-1]); err == nil && v.Live {
			if v.Running {
				return RunView{}, startingRefusal{&TicketRefusal{
					Reason: id + "'s run " + v.ID + " is still working; try again when its turn ends"}}
			}
			if err := t.Stop(v.ID); err != nil && !errors.Is(err, ErrRunClosed) && !errors.Is(err, ErrNoRun) {
				return RunView{}, err
			}
		}
	}
	if tk.Review {
		return t.openReview(ctx, project, tk.Ticket, config.RolePlanner, "",
			func(run string) (TicketView, error) { return t.tickets.Start(project, id, run) })
	}
	pl, err := t.place(ctx, project, tk.Ticket)
	if err != nil {
		return RunView{}, err
	}
	undo, err := t.prepare(ctx, id, pl)
	if err != nil {
		return RunView{}, err
	}

	var profile string
	if pv, err := t.projects.Get(project); err == nil && pv.TicketShell() {
		profile = shellProfile
	}
	tr := &ticketRun{project: project, ticket: id, place: pl, profile: profile}
	tr.ctx, tr.cancel = context.WithCancel(context.Background())
	v, err := t.runs.Create(ctx, RunRequest{
		Mode: ModeAutonomous, Title: id + ": " + tk.Title, ProjectID: project, Model: t.model(config.RoleImplementer),
		TicketID: id, Worktree: pl.worktree, Branch: pl.branch, Profile: profile,
		Tools:  []tools.Tool{newTicketDone(tr.record)},
		OnTurn: t.turnHandler(tr),
	})
	if err != nil {
		tr.cancel()
		undo()
		return RunView{}, err
	}
	tr.run = v.ID
	if _, err := t.tickets.Start(project, id, v.ID); err != nil {
		tr.cancel()
		if rmErr := t.runs.Remove(v.ID); rmErr != nil {
			slog.Warn("a ticket run that could not start was not deleted", "run", v.ID, "err", rmErr)
		}
		undo()
		return RunView{}, err
	}
	t.mu.Lock()
	t.byRun[v.ID] = tr
	t.mu.Unlock()
	files, images := t.attached(project, tk.Ticket, v.Model)
	op := RunOp{Op: OpSubmit, Text: ticketText(tk.Ticket, files) + t.planContext(project, tk.Ticket) + ticketRule,
		Images: images}
	if err := t.runs.Apply(v.ID, op); err != nil {
		t.finish(project, id, v.ID, TicketBlocked, "the ticket could not be sent to the run: "+err.Error(), false)
	}
	return t.runs.Get(v.ID)
}

// prepare gives the ticket its worktree on its branch, reusing what an earlier run left, and
// returns how to take back what it created.
func (t *TicketRuns) prepare(ctx context.Context, id string, pl ticketPlace) (func(), error) {
	switch {
	case !isCheckout(pl.repo):
		return nil, refuse("%s is not a git checkout", pl.repo)
	case pl.main == "":
		return nil, refuse("%s has no main or master branch", pl.repo)
	}
	if err := gitx.Exclude(ctx, pl.repo, "/"+runTmp+"/"); err != nil {
		return nil, err
	}
	branch, dir := gitx.BranchExists(ctx, pl.repo, pl.branch), pathExists(pl.worktree)
	switch {
	case branch && dir:
		return func() {}, nil
	case dir:
		return nil, refuse("%s is in the way of the worktree for %s; remove it", pl.worktree, id)
	}
	if isCheckout(pl.dir) {
		if err := gitx.Exclude(ctx, pl.dir, "/.aigem/worktrees/"); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(pl.worktree), 0o755); err != nil {
		return nil, err
	}
	base := pl.main
	if branch {
		base = ""
	}
	if err := gitx.WorktreeAdd(ctx, pl.repo, pl.worktree, pl.branch, base); err != nil {
		return nil, refuse("could not create the worktree: %v", err)
	}
	return func() { t.unplace(pl, !branch) }, nil
}

// Recover blocks the tickets a previous daemon left running and sends the plans it left planning
// to review: their runs did not survive it.
func (t *TicketRuns) Recover() {
	for _, p := range t.projects.List() {
		views, err := t.tickets.List(p.ID)
		if err != nil {
			slog.Warn("a project's tickets could not be read on start", "project", p.ID, "err", err)
			continue
		}
		for _, v := range views {
			n := len(v.Runs)
			if n == 0 || t.live(v.Runs[n-1]) {
				continue
			}
			switch {
			case v.Status == TicketRunning && v.Progress == nil:
				t.finish(p.ID, v.ID, v.Runs[n-1], TicketBlocked, "the daemon restarted", false)
			case v.Status == TicketPlanning:
				t.review(p.ID, v.ID, v.Runs[n-1], "the daemon restarted", "")
			}
		}
	}
}

// Close stops every delivery in flight - a check is killed, a merge that has begun finishes -
// and waits for them, bounded. A ticket left running is blocked by Recover on the next start.
func (t *TicketRuns) Close() {
	t.mu.Lock()
	t.closed = true
	trs := make([]*ticketRun, 0, len(t.byRun))
	for _, tr := range t.byRun {
		trs = append(trs, tr)
	}
	t.mu.Unlock()
	for _, tr := range trs {
		tr.cancel()
	}
	if !waitFor(&t.turns, closeTurnsWait) {
		slog.Warn("a ticket run was still delivering when the daemon stopped waiting for it")
	}
}

// Stop ends a run's session and keeps its record; a ticket it drove becomes blocked. The ticket
// is blocked first, so the end of the interrupted turn finds the run already let go.
func (t *TicketRuns) Stop(run string) error {
	drove := t.detach(run, "stopped by a person")
	err := t.runs.Stop(run)
	if drove && errors.Is(err, ErrRunClosed) {
		// It finished its ticket, which ends the run, while this was waiting for it.
		return nil
	}
	return err
}

// Pause stops a ticket run and keeps it resumable: the run keeps its ticket, its worktree and
// its role, and the turn end the interruption produces decides nothing. The ticket is left in
// the state it is in - running or planning - so the paused run still owns it and a second run
// cannot take it over. A run this coordinator does not drive is paused as it is.
func (t *TicketRuns) Pause(run string) error {
	tr := t.find(run)
	if tr == nil {
		return t.runs.Pause(run)
	}
	// Cancel first: a check or a delivery gate in flight stops, and the ticket is
	// left for the resume instead of being blocked by the interruption. A merge
	// that has begun is not cancelled - it finishes, and then there is nothing
	// left to pause.
	tr.cancel()
	tr.mu.Lock()
	if tr.gone {
		tr.mu.Unlock()
		// It finished its ticket while this was arriving: the run is closed, and
		// pausing it is the state conflict the registry reports.
		return t.runs.Pause(run)
	}
	// The flag goes up before the session stops, so the turn end the stop
	// interrupts finds the run paused and decides nothing.
	tr.paused = true
	tr.mu.Unlock()
	if err := t.runs.Pause(run); err != nil {
		// The registry refused: the run was not live to pause. When the record
		// says paused, another pause landed and this flag stays up; otherwise
		// the run is gone or closing and the flag comes back down.
		if rec, gerr := t.runs.Get(run); gerr != nil || rec.Status != RunPaused {
			tr.mu.Lock()
			tr.paused = false
			tr.mu.Unlock()
		}
		return err
	}
	return nil
}

// finishTool is the tool that ends tr's work.
func finishTool(tr *ticketRun) string {
	if tr.reviewer != "" {
		return "review_done"
	}
	if tr.plan {
		return "plan_done"
	}
	return "ticket_done"
}

// resumeText is what a resumed run is told: it continues the ticket, not a new
// one. The startup scenario is not repeated - the conversation carries it.
func resumeText(tr *ticketRun) string {
	if tr.reviewer != "" {
		return "The run was paused and resumed by a person. Continue the review from where it stopped; the " +
			"review so far is in the conversation. Call " + finishTool(tr) + " when the review is complete."
	}
	if tr.plan {
		return "The run was paused and resumed by a person. Continue planning the ticket from where it " +
			"stopped; the plan so far is in the conversation. Call plan_done when the plan is ready for review."
	}
	return "The run was paused and resumed by a person. Continue the ticket's work from where it " +
		"stopped; the work so far is in the conversation and the worktree. Call ticket_done when the work is complete."
}

// Resume brings a paused ticket run back under its own id: the same role, tools,
// worktree and ticket link, and one new turn that continues the saved conversation
// instead of replaying the start. A run that no longer drives its ticket - it is
// done, closed or handed to another run - is not resumed: the run is closed for
// good and the conflict is reported. A chat run, which no ticket run drives, is
// resumed with the project's chat tools it was opened with.
func (t *TicketRuns) Resume(ctx context.Context, run string) (RunView, error) {
	tr := t.find(run)
	if tr == nil {
		rec, err := t.runs.Get(run)
		if err != nil {
			return RunView{}, err
		}
		if rec.TicketID != "" {
			// A ticket run the coordinator no longer drives has lost its
			// place; resuming it would bring a ticket worker back without
			// its ticket, its role or its tools.
			return RunView{}, fmt.Errorf("%w: run %s is not driven by the ticket coordinator", ErrRunState, run)
		}
		// A chat run comes back with the tools it was opened with: the
		// project's ticket tools, and none when it had no project.
		var req RunRequest
		if rec.ProjectID != "" {
			req.Tools = t.ChatTools(rec.ProjectID)
		}
		return t.runs.Resume(ctx, run, req)
	}
	tr.mu.Lock()
	if tr.gone || !tr.paused {
		tr.mu.Unlock()
		return RunView{}, fmt.Errorf("%w: run %s is not paused", ErrRunState, run)
	}
	tr.mu.Unlock()

	// The ticket must still be this run's to drive, or the run has lost its
	// right to continue and is closed for good rather than resumed.
	tk, err := t.tickets.Get(tr.project, tr.ticket)
	owned := err == nil && lastRun(tk.Ticket, tr.run)
	if owned && tr.plan {
		owned = tk.Status == TicketPlanning
	} else if owned {
		owned = tk.Status == TicketRunning || tk.Status == TicketBlocked
	}
	if !owned {
		t.discard(run)
		return RunView{}, fmt.Errorf("%w: run %s no longer drives %s", ErrRunState, run, tr.ticket)
	}

	// A fresh ctx and a new generation: the pause cancelled the old one, and a
	// delivery of the resumed run must be able to stop again; the generation
	// raises so the closed session's late turn end decides nothing of this one.
	tr.mu.Lock()
	tr.paused = false
	tr.gen++
	tr.ctx, tr.cancel = context.WithCancel(context.Background())
	tr.mu.Unlock()

	var req RunRequest
	switch {
	case tr.reviewer != "":
		tr.verdict.Store(nil)
		req = RunRequest{Profile: tr.profile, Tools: t.reviewTools(tr)}
	case tr.plan:
		req = RunRequest{Profile: tr.profile, Tools: t.planTools(tr)}
	default:
		req = RunRequest{Profile: tr.profile, Tools: []tools.Tool{newTicketDone(tr.record)}}
	}
	req.OnTurn = t.turnHandler(tr)
	v, err := t.runs.Resume(ctx, run, req)
	if err != nil {
		// The session could not be rebuilt: the run stays paused, as the
		// registry leaves it, and the flag goes back up so no turn end is
		// read as live.
		tr.mu.Lock()
		tr.paused = true
		tr.mu.Unlock()
		return RunView{}, err
	}
	// One new turn, with the saved context: the ticket is not sent again and no
	// second run id joins it - the turn start finds the ticket already the run's.
	if err := t.runs.Apply(run, RunOp{Op: OpSubmit, Text: resumeText(tr)}); err != nil {
		slog.Warn("a resumed ticket run could not be sent on", "run", run, "err", err)
	}
	return v, nil
}

// discard lets go of a paused run that can no longer resume: the record is
// closed for good and the run's place in the coordinator is gone.
func (t *TicketRuns) discard(run string) {
	t.mu.Lock()
	tr := t.byRun[run]
	t.mu.Unlock()
	if tr != nil {
		tr.mu.Lock()
		tr.gone = true
		tr.mu.Unlock()
	}
	t.release(run)
	if err := t.runs.Stop(run); err != nil && !errors.Is(err, ErrRunClosed) &&
		!errors.Is(err, ErrNoRun) && !errors.Is(err, ErrRunsClosed) {
		slog.Warn("a run that lost its ticket could not be closed", "run", run, "err", err)
	}
}

// find returns the ticket run a coordinator drives, or nil.
func (t *TicketRuns) find(run string) *ticketRun {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.byRun[run]
}

// Remove deletes a run; a ticket it drove becomes blocked.
func (t *TicketRuns) Remove(run string) error {
	t.detach(run, "the run was deleted")
	return t.runs.Remove(run)
}

// RemoveInactive deletes a run that is not live and not mid-transition, the
// conditional removal a person working through a list of runs asks for. The
// registry refuses a live or changing run before the coordinator lets go of
// anything, so a stale tab pressing delete on a running run gets a conflict
// with the ticket still attached to the run and its conversation intact.
func (t *TicketRuns) RemoveInactive(run string) error {
	if err := t.runs.RemoveInactive(run); err != nil {
		return err
	}
	t.detach(run, "the run was deleted")
	return nil
}

// detach lets go of a run's ticket and reports whether the run drove one.
func (t *TicketRuns) detach(run, reason string) bool {
	tr := t.release(run)
	if tr == nil {
		return false
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.gone {
		return true
	}
	tr.gone = true
	v, err := t.tickets.Get(tr.project, tr.ticket)
	switch {
	case err != nil:
	case tr.plan && (v.Status == TicketPlanning || v.Status == TicketReview):
		t.review(tr.project, tr.ticket, run, reason, "")
	case !tr.plan && (v.Status == TicketRunning || v.Status == TicketBlocked):
		t.finish(tr.project, tr.ticket, run, TicketBlocked, reason, v.MergePending)
	}
	return true
}

// Merge repeats the merge for a ticket blocked on one; a refusal carries the same reasons. It
// is not tied to the request that asked: a merge is not cancelled once it begins.
func (t *TicketRuns) Merge(ctx context.Context, project, id string) (TicketView, error) {
	ctx = context.WithoutCancel(ctx)
	v, err := t.tickets.Get(project, id)
	if err != nil {
		return TicketView{}, err
	}
	waiting := func(v TicketView) bool { return v.Status == TicketBlocked && v.MergePending && len(v.Runs) > 0 }
	if !waiting(v) {
		return TicketView{}, refuse("%s is not waiting for a merge", id)
	}
	run := v.Runs[len(v.Runs)-1]
	pl, err := t.place(ctx, project, v.Ticket)
	if err != nil {
		return TicketView{}, err
	}
	sha, reason := t.merge(ctx, pl, func() bool {
		v, err := t.tickets.Get(project, id)
		return err == nil && waiting(v) && lastRun(v.Ticket, run)
	})
	switch {
	case reason != "":
		return TicketView{}, refuse("%s", reason)
	case sha == "":
		return TicketView{}, refuse("%s is not waiting for a merge", id)
	}
	if tr := t.release(run); tr != nil {
		tr.mu.Lock()
		tr.gone = true
		tr.mu.Unlock()
	}
	t.complete(project, id, pl, merged(pl, sha), run, sha)
	return t.tickets.Get(project, id)
}

// Worktrees lists the aigem/* branches of every repository in the project.
func (t *TicketRuns) Worktrees(ctx context.Context, project string) ([]Worktree, error) {
	repos, err := t.projects.Repositories(ctx, project)
	if err != nil {
		return nil, err
	}
	views, err := t.tickets.List(project)
	if err != nil {
		return nil, err
	}
	out := []Worktree{}
	for _, r := range repos {
		branches, err := gitx.Branches(ctx, r.Dir, "aigem")
		if err != nil {
			return nil, err
		}
		paths, err := gitx.Worktrees(ctx, r.Dir)
		if err != nil {
			return nil, err
		}
		for _, b := range branches {
			w := Worktree{Repo: r.Name, Name: strings.TrimPrefix(b, "aigem/"), Path: paths[b], State: "kept"}
			if i := slices.IndexFunc(views, func(v TicketView) bool { return v.ID == w.Name }); i >= 0 {
				w.Ticket = w.Name
				if n := len(views[i].Runs); n > 0 {
					w.Run = views[i].Runs[n-1]
				}
			}
			switch {
			case t.live(w.Run):
				w.State = "running"
			case w.Path == "" && r.Main != "" && gitx.IsMerged(ctx, r.Dir, b, r.Main):
				w.State = "merged"
			}
			out = append(out, w)
		}
	}
	return out, nil
}

// Discard removes a ticket's worktree, changes and all, and its branch, unless its run is live.
func (t *TicketRuns) Discard(ctx context.Context, project, name string) error {
	pv, err := t.projects.Get(project)
	if err != nil {
		return err
	}
	list, err := t.Worktrees(ctx, project)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(w Worktree) bool { return w.Name == name })
	if i < 0 {
		return ErrNoWorktree
	}
	w := list[i]
	if w.State == "running" {
		return refuse("%s is worked on by the live run %s; stop it first", name, w.Run)
	}
	if v, err := t.tickets.Get(project, w.Ticket); err == nil && v.Status == TicketBlocked && v.MergePending {
		return refuse("%s is waiting for a merge; close the ticket or retry the merge first", name)
	}
	repo := filepath.Join(pv.Dir, w.Repo)
	if w.Path != "" {
		if err := gitx.WorktreeRemove(ctx, repo, w.Path, true); err != nil {
			return err
		}
	}
	return gitx.BranchDelete(ctx, repo, "aigem/"+name)
}

// turnHandler is the OnTurn closure for the run's session of the moment: it
// carries the generation the session was opened under, so events of an older
// session - a pause closed it, yet its follow can deliver a late turn end -
// are told apart from the live session's.
func (t *TicketRuns) turnHandler(tr *ticketRun) func(uisession.Event) {
	tr.mu.Lock()
	gen := tr.gen
	tr.mu.Unlock()
	return func(ev uisession.Event) { t.onTurn(tr, gen, ev) }
}

func (t *TicketRuns) onTurn(tr *ticketRun, gen int, ev uisession.Event) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.turns.Add(1)
	t.mu.Unlock()
	defer t.turns.Done()

	tr.mu.Lock()
	defer tr.mu.Unlock()
	// A paused run decides nothing: the turn end the pause interrupted, or any
	// other event arriving late, must not deliver, merge, review or continue.
	// Nor does a resumed run take a word from the session before its pause:
	// that session's late turn end belongs to a generation that is gone.
	if tr.gone || tr.paused || gen != tr.gen {
		return
	}
	switch ev.Kind {
	case uisession.KindTurnStart:
		start := t.tickets.Start
		if tr.plan {
			start = t.tickets.StartPlan
		}
		if _, err := start(tr.project, tr.ticket, tr.run); err != nil {
			slog.Warn("a ticket run's new turn could not take its ticket back", "ticket", tr.ticket, "err", err)
		}
	case uisession.KindTurnEnd:
		summary, verdict := tr.summary.Swap(nil), tr.verdict.Swap(nil)
		ended := summary != nil || verdict != nil
		// Only a turn that holds its ticket running (planning, for a planner) decides; a turn that
		// could not take the ticket back, or a turn_end delivered twice, finds it in another state.
		tk, err := t.tickets.Get(tr.project, tr.ticket)
		want := TicketRunning
		if tr.plan {
			want = TicketPlanning
		}
		switch {
		case err != nil || !lastRun(tk.Ticket, tr.run):
		case tk.Status != want:
		case !ended && strings.TrimSpace(ev.Text) == "" && !ev.Interrupted && ev.Error == "":
			t.continueOrBlock(tr)
		case tr.plan:
			tr.gone = true
			t.review(tr.project, tr.ticket, tr.run, planWords(ev, summary), planDone(summary, ev))
		case !ended || ev.Interrupted || ev.Error != "":
			t.finish(tr.project, tr.ticket, tr.run, TicketBlocked, lastWords(ev), false)
		case verdict != nil:
			t.decideReview(tr, verdict)
		default:
			t.deliver(tr, tk.Title, *summary)
		}
	}
}

// maxAutoContinues is how many times a ticket run that ended a turn with an empty answer is sent on
// by itself before its ticket blocks. A run its budget stopped blocks at once, with its wrap-up.
const maxAutoContinues = 5

// continueOrBlock sends a run that ended with an empty answer on with a new turn, or blocks its
// ticket once it has done so maxAutoContinues times; a planner's goes to review instead. It is
// called with tr.mu held. A turn a person started in between takes the message in; ErrBusy, when
// that turn just ended, leaves it to them.
func (t *TicketRuns) continueOrBlock(tr *ticketRun) {
	block := func(reason string) {
		if tr.plan {
			tr.gone = true
			t.review(tr.project, tr.ticket, tr.run, reason, "")
			return
		}
		t.finish(tr.project, tr.ticket, tr.run, TicketBlocked, reason, false)
	}
	if tr.continues >= maxAutoContinues {
		reason := "**Blocked:** the run kept ending its turn with an empty answer.\n\n" +
			"**To unblock:** reply in the run to send it on, or check the model."
		if tr.plan {
			reason = "the planner kept ending its turn with an empty answer"
		}
		block(reason)
		return
	}
	n, what := tr.continues+1, "ticket"
	if tr.plan {
		what = "plan"
	}
	text := fmt.Sprintf("Automatic continue (%d of %d): this turn stopped before the work was done. Go on from "+
		"where you stopped and finish the %s. Call %s when the work is complete.",
		n, maxAutoContinues, what, finishTool(tr))
	switch err := t.runs.Apply(tr.run, RunOp{Op: OpSubmit, Text: text}); {
	case err == nil:
		tr.continues = n
	case !errors.Is(err, uisession.ErrBusy):
		block("the run could not be continued: " + err.Error())
	}
}

// deliver commits what the run left in its worktree, runs the repository's check and merges.
// It is called with tr.mu held. A cancelled tr.ctx means the run was stopped, deleted or the
// daemon is closing: nothing more is written, except that a commit or a merge that has begun
// finishes.
func (t *TicketRuns) deliver(tr *ticketRun, title, summary string) {
	ctx, pl := tr.ctx, tr.place
	block := func(reason string, merge bool) {
		if ctx.Err() == nil {
			t.finish(tr.project, tr.ticket, tr.run, TicketBlocked, reason, merge)
		}
	}
	msg := fmt.Sprintf("aigem: %s (%s, %s)", title, tr.ticket, tr.run)
	if _, err := gitx.CommitAll(context.WithoutCancel(ctx), pl.worktree, msg); err != nil {
		block("could not commit the worktree: "+err.Error(), false)
		return
	}
	if reason := checkWorktree(ctx, pl); reason != "" {
		block(reason, false)
		return
	}
	sha, reason := t.merge(ctx, pl, func() bool {
		tk, err := t.tickets.Get(tr.project, tr.ticket)
		return ctx.Err() == nil && err == nil && tk.Status == TicketRunning && lastRun(tk.Ticket, tr.run)
	})
	if reason != "" {
		block(reason+"\n\nThe agent's summary: "+summary, true)
		return
	}
	if sha == "" {
		return
	}
	tr.gone = true
	t.release(tr.run)
	t.complete(tr.project, tr.ticket, pl, summary+"\n\n"+merged(pl, sha), tr.run, sha)
}

// merge brings the ticket's branch into main in the repository's own checkout, one merge per
// repository at a time. Once begun it is not cancelled - a merge killed half-way would leave
// the person's checkout mid-merge - and each git command is bounded by gitx.Timeout instead.
// It merges nothing and returns no reason when still, asked under the lock, says the ticket
// no longer waits for this merge.
func (t *TicketRuns) merge(ctx context.Context, pl ticketPlace, still func() bool) (string, string) {
	ctx = context.WithoutCancel(ctx)
	t.mu.Lock()
	mu := t.merging[pl.repo]
	if mu == nil {
		mu = &sync.Mutex{}
		t.merging[pl.repo] = mu
	}
	t.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	if !still() {
		return "", ""
	}

	clean, err := gitx.IsClean(ctx, pl.repo)
	if err != nil {
		return "", "could not read the main checkout: " + err.Error()
	}
	if !clean {
		return "", "the main checkout has uncommitted changes"
	}
	cur, err := gitx.CurrentBranch(ctx, pl.repo)
	if err != nil {
		return "", "could not read the main checkout: " + err.Error()
	}
	if cur != pl.main {
		return "", fmt.Sprintf("the main checkout is on %s, not %s", cur, pl.main)
	}
	sha, err := gitx.Merge(ctx, pl.repo, pl.branch)
	if err == nil {
		return sha, ""
	}
	files, _ := gitx.ConflictFiles(ctx, pl.repo)
	if len(files) == 0 {
		return "", "the merge failed: " + err.Error()
	}
	if err := gitx.MergeAbort(ctx, pl.repo); err != nil {
		slog.Error("a conflicting merge could not be aborted", "repo", pl.repo, "err", err)
	}
	return "", fmt.Sprintf("merging %s into %s conflicts in: %s", pl.branch, pl.main, strings.Join(files, ", "))
}

// complete records a merged ticket: the run ends, the worktree goes unless a person's turn
// left changes in it, the branch stays.
func (t *TicketRuns) complete(project, id string, pl ticketPlace, comment, run, sha string) {
	if err := t.runs.Stop(run); err != nil && !errors.Is(err, ErrRunClosed) && !errors.Is(err, ErrNoRun) {
		slog.Warn("a merged ticket's run could not be stopped", "run", run, "err", err)
	}
	if err := gitx.WorktreeRemove(context.Background(), pl.repo, pl.worktree, false); err != nil {
		comment += fmt.Sprintf("\n\nThe worktree was kept at %s: %v", pl.worktree, err)
	}
	if !gitx.MergeOf(context.Background(), pl.repo, sha, pl.branch) {
		sha = ""
	}
	v, err := t.tickets.Finish(project, id, run, TicketDone, comment, false, sha)
	if err != nil {
		slog.Warn("a ticket run's outcome could not be recorded", "ticket", id, "err", err)
		return
	}
	t.finished(project, v, comment)
}

func (t *TicketRuns) finish(project, id, run, status, comment string, mergePending bool) {
	v, err := t.tickets.Finish(project, id, run, status, comment, mergePending, "")
	if err != nil {
		slog.Warn("a ticket run's outcome could not be recorded", "ticket", id, "err", err)
		return
	}
	t.finished(project, v, comment)
}

// openTicketRun opens tr's autonomous run from req and lets move hand it the ticket. When move
// refuses (a second click finds the ticket already moved) the run is deleted again.
func (t *TicketRuns) openTicketRun(ctx context.Context, tr *ticketRun, req RunRequest,
	move func(run string) (TicketView, error)) (RunView, TicketView, error) {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return RunView{}, TicketView{}, ErrRunsClosed
	}
	tr.ctx, tr.cancel = context.WithCancel(context.Background())
	req.Mode, req.ProjectID, req.TicketID, req.OnTurn = ModeAutonomous, tr.project, tr.ticket, t.turnHandler(tr)
	v, err := t.runs.Create(ctx, req)
	if err != nil {
		tr.cancel()
		return RunView{}, TicketView{}, err
	}
	tr.run = v.ID
	// Registered before the move, so a Stop in between finds the run and lets its ticket go.
	t.mu.Lock()
	t.byRun[v.ID] = tr
	t.mu.Unlock()
	moved, err := move(v.ID)
	if err != nil {
		t.release(v.ID)
		if rmErr := t.runs.Remove(v.ID); rmErr != nil {
			slog.Warn("a ticket run that could not start was not deleted", "run", v.ID, "err", rmErr)
		}
		return RunView{}, TicketView{}, err
	}
	return v, moved, nil
}

// release lets go of a run's ticket run and cancels what it has in flight.
func (t *TicketRuns) release(run string) *ticketRun {
	t.mu.Lock()
	tr := t.byRun[run]
	delete(t.byRun, run)
	t.mu.Unlock()
	if tr != nil {
		tr.cancel()
	}
	return tr
}

func (t *TicketRuns) live(run string) bool {
	v, err := t.runs.Get(run)
	return err == nil && v.Live
}

// place is where a ticket's work happens: its project directory, its repository, the branch it
// merges into, its worktree and its branch.
func (t *TicketRuns) place(ctx context.Context, project string, tk Ticket) (ticketPlace, error) {
	pv, err := t.projects.Get(project)
	if err != nil {
		return ticketPlace{}, err
	}
	if tk.Repo != "" && (!filepath.IsLocal(tk.Repo) || filepath.Base(tk.Repo) != tk.Repo) {
		return ticketPlace{}, refuse("%q is not a repository of this project", tk.Repo)
	}
	repo := filepath.Join(pv.Dir, tk.Repo)
	return ticketPlace{
		dir: pv.Dir, repo: repo, main: gitx.MainBranch(ctx, repo),
		worktree: filepath.Join(pv.Dir, ".aigem", "worktrees", tk.ID), branch: "aigem/" + tk.ID,
	}, nil
}

// unplace removes a ticket's worktree and, when asked, its branch, logging what git refuses.
func (t *TicketRuns) unplace(pl ticketPlace, branch bool) {
	ctx := context.Background()
	if err := gitx.WorktreeRemove(ctx, pl.repo, pl.worktree, true); err != nil {
		slog.Warn("a ticket's worktree could not be removed", "path", pl.worktree, "err", err)
	}
	if !branch {
		return
	}
	if err := gitx.BranchDelete(ctx, pl.repo, pl.branch); err != nil {
		slog.Warn("a ticket's branch could not be deleted", "branch", pl.branch, "err", err)
	}
}

// checkWorktree runs the repository's declared check in the worktree and returns why it
// failed, or "". The command is read from the main checkout; the code it runs is the run's.
func checkWorktree(ctx context.Context, pl ticketPlace) string {
	check, err := readCheck(pl.repo)
	if err != nil {
		return "could not read the check: " + err.Error()
	}
	if check == "" {
		return ""
	}
	out, err := runCheck(ctx, pl.worktree, check)
	if err == nil {
		return ""
	}
	return fmt.Sprintf("the check `%s` failed: %v\n\n```\n%s\n```", check, err, out)
}

func merged(pl ticketPlace, sha string) string {
	return fmt.Sprintf("Merged %s into %s as %s.", pl.branch, pl.main, sha[:min(12, len(sha))])
}

// lastWords is what a turn that did not finish its ticket leaves on it.
func lastWords(ev uisession.Event) string {
	switch {
	case ev.Interrupted:
		return "interrupted"
	case ev.Error != "":
		return "the turn ended with an error: " + ev.Error
	case strings.TrimSpace(ev.Text) != "":
		return ev.Text
	}
	return "the turn ended without ticket_done"
}

// ticketText is a ticket as a run reads it: its title, body, discussion and attachments.
func ticketText(tk Ticket, files []runFile) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s: %s\n\n", tk.ID, tk.Title)
	if tk.Body != "" {
		b.WriteString(tk.Body + "\n\n")
	}
	if len(tk.Comments) > 0 {
		b.WriteString("## Discussion\n\n")
		for _, c := range tk.Comments {
			fmt.Fprintf(&b, "%s: %s\n\n", c.By, c.Text)
		}
	}
	if len(files) > 0 {
		b.WriteString("## Attachments\n\nA file not shown to you cannot be opened from here.\n\n")
		for _, f := range files {
			fmt.Fprintf(&b, "- %s (%s, %d bytes", strings.Join(strings.Fields(f.Name), " "), f.MIME, f.Size)
			if f.ticket != tk.ID {
				fmt.Fprintf(&b, ", from parent %s", f.ticket)
			}
			if f.shown {
				b.WriteString("): shown to you as an image in this message\n")
			} else {
				b.WriteString("): not shown to you\n")
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// planContext is what a subticket run reads of the plan it is part of: the parent ticket with its
// discussion, where the planner's summary is, and the subtickets beside it.
func (t *TicketRuns) planContext(project string, tk Ticket) string {
	if tk.Parent == "" {
		return ""
	}
	p, err := t.tickets.Get(project, tk.Parent)
	if err != nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Part of %s: %s\n\n", p.ID, p.Title)
	if p.Body != "" {
		b.WriteString(p.Body + "\n\n")
	}
	for _, c := range p.Comments {
		fmt.Fprintf(&b, "%s: %s\n\n", c.By, c.Text)
	}
	b.WriteString("### Subtickets of " + p.ID + "\n\n")
	all, _ := t.tickets.List(project)
	for _, k := range all {
		if k.Parent != p.ID {
			continue
		}
		fmt.Fprintf(&b, "- %s: %s (%s)", k.ID, k.Title, k.Status)
		if len(k.DependsOn) > 0 {
			fmt.Fprintf(&b, ", waits for %s", strings.Join(k.DependsOn, ", "))
		}
		if k.ID == tk.ID {
			b.WriteString(", this ticket")
		}
		b.WriteString("\n")
	}
	return b.String() + "\n"
}

// A run's first message shows at most maxRunImages images of at most maxRunImageBytes each, so a
// ticket with many screenshots cannot fill the model's context. The images stay in the history,
// and go with every request of the run, until compaction summarizes that message.
const (
	maxRunImages     = 4
	maxRunImageBytes = 2 << 20
)

// runFile is one attachment as a run's first message lists it.
type runFile struct {
	Attachment
	ticket string
	shown  bool
}

// attached lists a ticket's attachments, then its parent's, since a subticket is a part of its
// parent's goal, and reads the PNG and JPEG images among them when the run's model reads images.
func (t *TicketRuns) attached(project string, tk Ticket, model string) ([]runFile, []llm.Image) {
	var files []runFile
	add := func(k Ticket) {
		for _, a := range k.Attachments {
			files = append(files, runFile{Attachment: a, ticket: k.ID})
		}
	}
	add(tk)
	if tk.Parent != "" {
		if p, err := t.tickets.Get(project, tk.Parent); err == nil {
			add(p.Ticket)
		}
	}
	if !t.vision(model) {
		return files, nil
	}
	var images []llm.Image
	for i := range files {
		f := &files[i]
		image := f.MIME == "image/png" || f.MIME == "image/jpeg"
		if !image || f.Size > maxRunImageBytes || len(images) == maxRunImages {
			continue
		}
		data, err := t.tickets.ReadAttachment(project, f.ticket, f.ID)
		if err != nil {
			slog.Warn("a ticket image could not be read for its run", "ticket", f.ticket, "err", err)
			continue
		}
		images = append(images, llm.Image{MediaType: f.MIME, Data: base64.StdEncoding.EncodeToString(data)})
		f.shown = true
	}
	return files, images
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}
