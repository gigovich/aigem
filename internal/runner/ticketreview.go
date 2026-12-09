package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/gitx"
	"github.com/gigovich/aigem/internal/tools"
)

// maxReviewDiff caps what one review_diff call returns.
const maxReviewDiff = 64 << 10

const (
	verdictApprove  = "approve"
	verdictFixes    = "fixes"
	verdictDelegate = "delegate"
	verdictReport   = "report"
)

// reviewVerdict is how a review run ended its round, recorded by its tool and read at the turn end.
type reviewVerdict struct{ kind, summary string }

const fixRule = "For each real problem call create_fix with a subticket body in Markdown with the sections " +
	"`## Context`, `## Current code`, `## Change`, `## Interfaces`, `## Done when` and `## Out of scope`. " +
	"A fix is done by one autonomous coding run that reads only its subticket and this ticket. Do not file " +
	"style nits or rewrites of working code."

// openReview opens a read-only review run of role on the review subticket tk at the project directory,
// lets move hand it the ticket and sends the changes to review. confirm marks a planner run that
// decides on the implementer's report and cannot delegate again.
func (t *TicketRuns) openReview(ctx context.Context, project string, tk Ticket, role string, confirm bool,
	report string, move func(run string) (TicketView, error)) (RunView, error) {
	t.mu.Lock()
	closed := t.closed
	t.mu.Unlock()
	if closed {
		return RunView{}, ErrRunsClosed
	}
	pl, err := t.place(ctx, project, tk)
	if err != nil {
		return RunView{}, err
	}
	tr := &ticketRun{project: project, ticket: tk.ID, review: role, confirm: confirm, profile: readOnlyProfile}
	tr.ctx, tr.cancel = context.WithCancel(context.Background())
	who := "planner"
	if role == config.RoleImplementer {
		who = "implementer"
	}
	v, err := t.runs.Create(ctx, RunRequest{
		Mode: ModeAutonomous, Profile: readOnlyProfile, Title: tk.ID + ": " + tk.Title + " (" + who + ")",
		ProjectID: project, TicketID: tk.ID, Dir: pl.repo, Tools: t.reviewTools(tr), Model: t.model(role),
		OnTurn: t.turnHandler(tr),
	})
	if err != nil {
		tr.cancel()
		return RunView{}, err
	}
	tr.run = v.ID
	t.mu.Lock()
	t.byRun[v.ID] = tr
	t.mu.Unlock()
	moved, err := move(v.ID)
	if err != nil {
		t.release(v.ID)
		if rmErr := t.runs.Remove(v.ID); rmErr != nil {
			slog.Warn("a review run that could not start was not deleted", "run", v.ID, "err", rmErr)
		}
		return RunView{}, err
	}
	text := t.reviewPrompt(ctx, project, moved.Ticket, tr, report)
	if err := t.runs.Apply(v.ID, RunOp{Op: OpSubmit, Text: text}); err != nil {
		t.finish(project, tk.ID, v.ID, TicketBlocked, "the review could not be sent to the run: "+err.Error(), false)
	}
	return t.runs.Get(v.ID)
}

// decideReview decides a review run's round at its turn end. It is called with tr.mu held and
// the review running under the run.
func (t *TicketRuns) decideReview(tr *ticketRun, verdict *reviewVerdict) {
	tr.gone = true
	t.release(tr.run)
	defer func() {
		if err := t.runs.Stop(tr.run); err != nil && !errors.Is(err, ErrRunClosed) && !errors.Is(err, ErrNoRun) &&
			!errors.Is(err, ErrRunsClosed) {
			slog.Warn("a review run could not be stopped", "run", tr.run, "err", err)
		}
	}()
	fixes := t.tickets.Fixes(tr.project, tr.run)
	switch {
	case verdict.kind == verdictApprove:
		v, err := t.tickets.ReviewApprove(tr.project, tr.ticket, tr.run, verdict.summary)
		t.settled(tr.project, v, err, verdict.summary)
	case fixes > 0:
		v, err := t.tickets.ReviewFixes(tr.project, tr.ticket, tr.run, verdict.summary)
		t.settled(tr.project, v, err, verdict.summary)
	case verdict.kind == verdictFixes:
		t.finish(tr.project, tr.ticket, tr.run, TicketBlocked, fmt.Sprintf("**Blocked:** the review asked for "+
			"fixes after %d rounds; a person decides.\n\n%s", maxReviewRounds, verdict.summary), false)
	default:
		role, confirm, report := config.RoleImplementer, false, ""
		if verdict.kind == verdictReport {
			role, confirm, report = config.RolePlanner, true, verdict.summary
		}
		tk, err := t.tickets.Get(tr.project, tr.ticket)
		if err == nil {
			_, err = t.openReview(context.Background(), tr.project, tk.Ticket, role, confirm, report,
				func(run string) (TicketView, error) { return t.tickets.Handover(tr.project, tr.ticket, tr.run, run) })
		}
		if err != nil {
			t.finish(tr.project, tr.ticket, tr.run, TicketBlocked, "the review could not be handed on: "+err.Error(), false)
		}
	}
}

// settled tells about a review a round left done or waiting for its fixes.
func (t *TicketRuns) settled(project string, v TicketView, err error, summary string) {
	if err != nil {
		slog.Warn("a review's round could not be recorded", "ticket", v.ID, "err", err)
		return
	}
	t.finished(project, v, summary)
}

// driving refuses a review tool call unless tr's run still drives its running review.
func (t *TicketRuns) driving(tr *ticketRun) error {
	v, err := t.tickets.Get(tr.project, tr.ticket)
	if err != nil {
		return err
	}
	_, err = reviewing([]Ticket{v.Ticket}, tr.ticket, tr.run)
	return err
}

// reviewTools are a review run's tools: it reads tickets and diffs, files fixes and ends its round
// with the verdict its role may give.
func (t *TicketRuns) reviewTools(tr *ticketRun) []tools.Tool {
	check := func() error { return t.driving(tr) }
	record := func(kind, summary string) (string, error) {
		summary = strings.TrimSpace(summary)
		if summary == "" {
			return "", errors.New("a summary is required")
		}
		tr.verdict.Store(&reviewVerdict{kind: kind, summary: summary})
		return "Recorded. End your turn now.", nil
	}
	out := append(t.ticketReadTools(tr.project, check),
		&planTool{"review_diff", "Show what a subticket of the reviewed ticket changed: the files and the diff " +
			"its merge into main brought.", idSchema,
			func(ctx context.Context, args json.RawMessage) (string, error) {
				var in struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(args, &in); err != nil {
					return "", err
				}
				if err := check(); err != nil {
					return "", err
				}
				return t.reviewDiff(ctx, tr, in.ID)
			}},
		&planTool{"create_fix", "File a fix subticket of the reviewed ticket. It runs before the review runs " +
			`again. repo is one of the project's repositories, "" for the project directory.`,
			`{"type":"object","properties":{"repo":{"type":"string"},"title":{"type":"string"},` +
				`"body":{"type":"string"},"dependsOn":` + depsSchema + `},"required":["title","body"]}`,
			func(ctx context.Context, args json.RawMessage) (string, error) {
				var in struct {
					Repo      string   `json:"repo"`
					Title     string   `json:"title"`
					Body      string   `json:"body"`
					DependsOn []string `json:"dependsOn"`
				}
				if err := json.Unmarshal(args, &in); err != nil {
					return "", err
				}
				if err := checkSections(in.Body); err != nil {
					return "", err
				}
				if err := t.planRepo(ctx, tr.project, in.Repo); err != nil {
					return "", err
				}
				v, err := t.tickets.AddFix(tr.project, tr.ticket, tr.run,
					NewTicket{Repo: in.Repo, Title: in.Title, Body: in.Body, DependsOn: in.DependsOn})
				if err != nil {
					return "", err
				}
				return "Created " + v.ID + ".", nil
			}},
	)
	summary := `{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}`
	if tr.review == config.RoleImplementer {
		return append(out, &planTool{"review_report", "End your review with a short Markdown report: what you " +
			"checked, what you found and the fixes you filed. The planner model decides on it.", summary,
			func(_ context.Context, args json.RawMessage) (string, error) {
				var in struct {
					Summary string `json:"summary"`
				}
				if err := json.Unmarshal(args, &in); err != nil {
					return "", err
				}
				if err := check(); err != nil {
					return "", err
				}
				return record(verdictReport, in.Summary)
			}})
	}
	out = append(out, &planTool{"review_done", "End the review round. verdict approve closes the review: " +
		"nothing must change. verdict fixes sends the fixes you filed with create_fix to run first.",
		`{"type":"object","properties":{"verdict":{"type":"string","enum":["approve","fixes"]},` +
			`"summary":{"type":"string","description":"Markdown: what you checked and what you found."}},` +
			`"required":["verdict","summary"]}`,
		func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Verdict string `json:"verdict"`
				Summary string `json:"summary"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			if err := check(); err != nil {
				return "", err
			}
			fixes := t.tickets.Fixes(tr.project, tr.run)
			switch in.Verdict {
			case verdictApprove:
				if fixes > 0 {
					return "", refuse("you filed %d fixes this round; call review_done with verdict fixes", fixes)
				}
			case verdictFixes:
				if v, err := t.tickets.Get(tr.project, tr.ticket); fixes == 0 && err == nil &&
					v.ReviewRound < maxReviewRounds {
					return "", refuse("file the fixes with create_fix first, or approve")
				}
			default:
				return "", refuse("verdict is approve or fixes")
			}
			return record(in.Verdict, in.Summary)
		}})
	if tr.confirm {
		return out
	}
	return append(out, &planTool{"delegate_review", "Hand this round's review to the implementer model, " +
		"with the reason. Use it when the changes are small, routine and low-risk.",
		`{"type":"object","properties":{"reason":{"type":"string"}},"required":["reason"]}`,
		func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			if err := check(); err != nil {
				return "", err
			}
			if n := t.tickets.Fixes(tr.project, tr.run); n > 0 {
				return "", refuse("you filed %d fixes this round; call review_done with verdict fixes", n)
			}
			return record(verdictDelegate, in.Reason)
		}})
}

// reviewDiff is the change a sibling subticket's merge brought, clipped to maxReviewDiff.
func (t *TicketRuns) reviewDiff(ctx context.Context, tr *ticketRun, id string) (string, error) {
	r, err := t.tickets.Get(tr.project, tr.ticket)
	if err != nil {
		return "", err
	}
	k, err := t.tickets.Get(tr.project, id)
	switch {
	case err != nil:
		return "", err
	case k.Parent != r.Parent || k.Review:
		return "", refuse("%s is not a subticket under review", id)
	case k.Merged == "":
		return "", refuse("%s has no merge into main", id)
	}
	dir, err := t.repoDir(tr.project, k.Repo)
	if err != nil {
		return "", err
	}
	stat, err := gitx.CommitDiff(ctx, dir, k.Merged, true)
	if err != nil {
		return "", err
	}
	diff, err := gitx.CommitDiff(ctx, dir, k.Merged, false)
	if err != nil {
		return "", err
	}
	out := stat + "\n\n" + diff
	if len(out) > maxReviewDiff {
		out = strings.ToValidUTF8(out[:maxReviewDiff], "") + "\n… the diff is cut here; read the files themselves."
	}
	return out, nil
}

func (t *TicketRuns) repoDir(project, repo string) (string, error) {
	pv, err := t.projects.Get(project)
	if err != nil {
		return "", err
	}
	return filepath.Join(pv.Dir, repo), nil
}

// reviewPrompt is a review run's first message: the reviewed ticket, what each subticket changed,
// the earlier rounds, the implementer's report for a confirm run, and the rule of its role.
func (t *TicketRuns) reviewPrompt(ctx context.Context, project string, r Ticket, tr *ticketRun, report string) string {
	var b strings.Builder
	if p, err := t.tickets.Get(project, r.Parent); err == nil {
		b.WriteString(ticketText(p.Ticket, nil))
	}
	b.WriteString("## Subtickets\n\n")
	all, _ := t.tickets.List(project)
	for _, k := range all {
		if k.Parent != r.Parent || k.Review {
			continue
		}
		fmt.Fprintf(&b, "### %s: %s (%s", k.ID, k.Title, k.Status)
		if k.Repo != "" {
			fmt.Fprintf(&b, ", repo %s", k.Repo)
		}
		b.WriteString(")\n\n")
		if k.Merged != "" {
			if dir, err := t.repoDir(project, k.Repo); err == nil {
				if stat, err := gitx.CommitDiff(ctx, dir, k.Merged, true); err == nil {
					fmt.Fprintf(&b, "Merged as %s:\n\n```\n%s\n```\n\n", k.Merged[:min(12, len(k.Merged))], stat)
				}
			}
		}
		if n := len(k.Comments); n > 0 && k.Comments[n-1].By == "aigem" {
			b.WriteString(k.Comments[n-1].Text + "\n\n")
		}
	}
	if len(r.Comments) > 0 {
		b.WriteString("## Earlier review rounds\n\n")
		for _, c := range r.Comments {
			fmt.Fprintf(&b, "%s: %s\n\n", c.By, c.Text)
		}
	}
	if report != "" {
		b.WriteString("## The implementer model's review\n\n" + report + "\n\n")
	}
	b.WriteString(reviewRule(tr, r.ReviewRound))
	return b.String()
}

func reviewRule(tr *ticketRun, round int) string {
	var b strings.Builder
	b.WriteString("## How to review\n\nYou review the ticket above as a whole, after its subtickets were merged " +
		"into main. You cannot change code. Read a subticket's diff with review_diff and the code with your read " +
		"tools. Look for bugs, points of the ticket that were missed, and tests or docs that were not updated.\n\n")
	if round < maxReviewRounds {
		fmt.Fprintf(&b, "This is round %d; at most %d rounds may ask for fixes. %s\n\n", round+1, maxReviewRounds, fixRule)
	} else {
		b.WriteString("No more fixes can be filed in this round.\n\n")
	}
	switch {
	case tr.review == config.RoleImplementer:
		b.WriteString("Then call review_report. You cannot close the review: the planner model decides on your " +
			"report.")
	case tr.confirm:
		b.WriteString("The implementer model reviewed the changes and filed no fixes; its report is above. Check " +
			"it, then call review_done: approve when nothing must change, or fixes after create_fix.")
	default:
		b.WriteString("First decide who reviews. When the changes are small, routine and low-risk, call " +
			"delegate_review with the reason and end your turn: the implementer model reviews them. Otherwise " +
			"review them yourself and call review_done: approve when nothing must change, or fixes after " +
			"create_fix.")
	}
	if round >= maxReviewRounds && tr.review != config.RoleImplementer {
		b.WriteString(" Verdict fixes now hands the review to a person.")
	}
	return b.String()
}
