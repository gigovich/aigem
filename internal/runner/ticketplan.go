package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/uisession"
)

const planRule = `## How to plan

Each subticket is done by one autonomous coding run with a small context. Besides the code, it
reads its subticket, this ticket with its discussion and your plan_done summary, and the titles
of the other subtickets. You cannot change code.

1. Read before you plan: open every file and function you will name, and cite them as ` + "`path:line`" + `.
2. Do not split what one run can do (one component or area, about 150 changed lines or less):
   create a single subticket that holds the whole task.
3. Write each subticket body in Markdown, 150 to 400 words, with these sections in this order:
   - ` + "`## Context`" + `: why, and which part of this ticket it covers.
   - ` + "`## Current code`" + `: ` + "`path:line`" + ` and what the code does now.
   - ` + "`## Change`" + `: the exact change as a bullet list; a short code block when it helps.
   - ` + "`## Interfaces`" + `: what it takes from or gives to other subtickets (names, types,
     routes), or "None".
   - ` + "`## Done when`" + `: a checklist (` + "`- [ ] ...`" + `) of checks the run can do itself: the
     tests to add or update and the commands to run. The run has no browser and no person to
     ask, so put a check that needs one on a last line ` + "`Person checks: ...`" + `.
   - ` + "`## Out of scope`" + `: what it must not touch.

   Use bullet lists, not long paragraphs, and backticks for files, functions and commands.
4. Link subtickets with dependencies when one needs another's result.
5. Before plan_done, check the subtickets: every point of this ticket is covered by exactly one,
   nothing overlaps, the order works, and each one can be understood alone. Use get_ticket
   only for drafts from an earlier plan. Fix a body with update_subticket.
6. Never plan a deploy, an install or a restart of aigem or any service: a person does that.

Then call plan_done with a short Markdown summary: one bullet per subticket.`

// subticketSections are the headings planRule asks every subticket body for, in order.
var subticketSections = []string{"Context", "Current code", "Change", "Interfaces", "Done when", "Out of scope"}

// checkSections refuses a subticket body that lacks one of subticketSections, naming the missing ones.
func checkSections(body string) error {
	if missing := missingSections(body); len(missing) > 0 {
		return refuse("the body lacks %s: write it in Markdown with the sections ## %s, as the plan "+
			"rules say", strings.Join(missing, ", "), strings.Join(subticketSections, ", ## "))
	}
	return nil
}

// missingSections lists the "## " headings of subticketSections that body lacks.
func missingSections(body string) []string {
	have := map[string]bool{}
	for line := range strings.Lines(body) {
		if h, ok := strings.CutPrefix(strings.TrimSpace(line), "## "); ok {
			have[strings.ToLower(strings.TrimSpace(h))] = true
		}
	}
	var out []string
	for _, s := range subticketSections {
		if !have[strings.ToLower(s)] {
			out = append(out, "## "+s)
		}
	}
	return out
}

// Plan opens a planner run on an open top-level ticket without subtickets: a read-only run at
// the ticket's repository main checkout that splits it into draft subtickets.
func (t *TicketRuns) Plan(ctx context.Context, project, id string) (RunView, error) {
	tk, err := t.tickets.Get(project, id)
	if err != nil {
		return RunView{}, err
	}
	if err := plannable(tk.Ticket, tk.Progress != nil); err != nil {
		return RunView{}, err
	}
	if n := len(tk.Runs); n > 0 && t.live(tk.Runs[n-1]) {
		return RunView{}, refuse("%s has a live run %s; stop it first", id, tk.Runs[n-1])
	}
	return t.openPlanner(ctx, project, tk, func(run string) (TicketView, error) {
		return t.tickets.StartPlan(project, id, run)
	})
}

// openPlanner opens a planner run, lets move hand it the ticket, and sends the ticket, its draft
// and the project's repositories as the first message. When move refuses (a second click finds
// the ticket already moved) the run is deleted again.
func (t *TicketRuns) openPlanner(ctx context.Context, project string, tk TicketView,
	move func(run string) (TicketView, error)) (RunView, error) {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return RunView{}, ErrRunsClosed
	}
	pl, err := t.place(ctx, project, tk.Ticket)
	if err != nil {
		return RunView{}, err
	}
	if !pathExists(pl.repo) {
		return RunView{}, refuse("%s does not exist", pl.repo)
	}
	repos, err := t.projects.Repositories(ctx, project)
	if err != nil {
		return RunView{}, err
	}
	tr := &ticketRun{project: project, ticket: tk.ID, plan: true}
	tr.ctx, tr.cancel = context.WithCancel(context.Background())
	v, err := t.runs.Create(ctx, RunRequest{
		Mode: ModeAutonomous, Profile: readOnlyProfile, Title: "Plan " + tk.ID + ": " + tk.Title,
		ProjectID: project, TicketID: tk.ID, Dir: pl.repo, Tools: t.planTools(tr), Model: t.model(config.RolePlanner),
		OnTurn: func(ev uisession.Event) { t.onTurn(tr, ev) },
	})
	if err != nil {
		tr.cancel()
		return RunView{}, err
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
			slog.Warn("a planner run that could not start was not deleted", "run", v.ID, "err", rmErr)
		}
		return RunView{}, err
	}
	all, _ := t.tickets.List(project)
	var draft []TicketView
	for _, k := range all {
		if k.Parent == tk.ID {
			draft = append(draft, k)
		}
	}
	files, images := t.attached(project, moved.Ticket, v.Model)
	op := RunOp{Op: OpSubmit, Text: planPrompt(moved.Ticket, files, draft, repos), Images: images}
	if err := t.runs.Apply(v.ID, op); err != nil {
		t.review(project, tk.ID, v.ID, "the ticket could not be sent to the run: "+err.Error(), "")
	}
	return t.runs.Get(v.ID)
}

// review hands a plan to a person with the comment the planner run left and ends the run's
// session: Revise opens a new planner. It may be called with tr.mu held, so it does not detach.
// A plan that ended with plan_done (done != "") is auto-approved when the ticket's saved
// AutoApprove says so at this moment; anything else waits for a person.
func (t *TicketRuns) review(project, id, run, comment string, done string) {
	v, err := t.tickets.PlanReview(project, id, run, comment)
	if err != nil {
		slog.Warn("a plan could not be handed to review", "ticket", id, "err", err)
		return
	}
	t.planned(project, v, comment)
	if done != "" && v.AutoApprove {
		t.autoApprove(project, id, run, done)
		return
	}
	t.release(run)
	if err := t.runs.Stop(run); err != nil && !errors.Is(err, ErrRunClosed) &&
		!errors.Is(err, ErrNoRun) && !errors.Is(err, ErrRunsClosed) {
		slog.Warn("a reviewed plan's run could not be stopped", "run", run, "err", err)
	}
}

// autoApprove approves a completed plan without a person: the plan's own Approve, the same
// readiness the manual button takes, and the planner's session ends. The subtickets go to the
// execution queue as ready tickets; the dispatcher starts the ones whose waits are done.
func (t *TicketRuns) autoApprove(project, id, run, done string) {
	v, err := t.tickets.Approve(project, id)
	if err != nil {
		// A plan_done with no subticket to approve is not a plan; it stays for a person.
		slog.Warn("an auto-approved plan could not be approved", "ticket", id, "err", err)
		t.release(run)
		if err := t.runs.Stop(run); err != nil && !errors.Is(err, ErrRunClosed) &&
			!errors.Is(err, ErrNoRun) && !errors.Is(err, ErrRunsClosed) {
			slog.Warn("an auto-approved plan's run could not be stopped", "run", run, "err", err)
		}
		return
	}
	t.approved(project, v, done)
	t.release(run)
	if err := t.runs.Stop(run); err != nil && !errors.Is(err, ErrRunClosed) &&
		!errors.Is(err, ErrNoRun) && !errors.Is(err, ErrRunsClosed) {
		slog.Warn("an auto-approved plan's run could not be stopped", "run", run, "err", err)
	}
}

// planWords is what a planner turn leaves on its ticket.
func planWords(ev uisession.Event, summary *string) string {
	switch {
	case ev.Interrupted || ev.Error != "":
		return lastWords(ev)
	case summary != nil:
		return *summary
	case strings.TrimSpace(ev.Text) != "":
		return ev.Text
	}
	return "the turn ended without plan_done"
}

// planDone reports the plan as plan_done left it: the summary when the turn ended cleanly with
// one, and "" when the turn was interrupted, errored or ended without plan_done. Success is
// read from the plan_done result, never from the comment's text or the drafts alone.
func planDone(summary *string, ev uisession.Event) string {
	if summary == nil || ev.Interrupted || ev.Error != "" {
		return ""
	}
	return *summary
}

func planPrompt(tk Ticket, files []runFile, draft []TicketView, repos []Repository) string {
	var b strings.Builder
	b.WriteString(ticketText(tk, files))
	b.WriteString("## Repositories\n\n- \"\" (the project directory)\n")
	for _, r := range repos {
		if r.Name != "" {
			fmt.Fprintf(&b, "- %s\n", r.Name)
		}
	}
	if len(draft) > 0 {
		b.WriteString("\n## Your draft\n\n")
		for _, k := range draft {
			fmt.Fprintf(&b, "- %s: %s", k.ID, k.Title)
			if k.Repo != "" {
				fmt.Fprintf(&b, " (repo %s)", k.Repo)
			}
			if len(k.DependsOn) > 0 {
				fmt.Fprintf(&b, " (waits for %s)", strings.Join(k.DependsOn, ", "))
			}
			b.WriteString("\n")
		}
	}
	b.WriteString("\n" + planRule)
	return b.String()
}

// Approve makes a reviewed plan's subtickets ready.
func (t *TicketRuns) Approve(project, id string) (TicketView, error) {
	return t.tickets.Approve(project, id)
}

// Reject deletes a reviewed plan's subtickets and opens the ticket again.
func (t *TicketRuns) Reject(project, id, reason string) (TicketView, error) {
	return t.tickets.Reject(project, id, reason)
}

// Revise opens a new planner run whose first message carries the draft and the discussion with
// the person's feedback.
func (t *TicketRuns) Revise(ctx context.Context, project, id, feedback string) (TicketView, error) {
	tk, err := t.tickets.Get(project, id)
	if err != nil {
		return TicketView{}, err
	}
	if tk.Status != TicketReview {
		return TicketView{}, refuse("%s is %s, not in review", id, tk.Status)
	}
	if _, err := t.openPlanner(ctx, project, tk, func(run string) (TicketView, error) {
		return t.tickets.Revise(project, id, run, feedback)
	}); err != nil {
		return TicketView{}, err
	}
	return t.tickets.Get(project, id)
}
