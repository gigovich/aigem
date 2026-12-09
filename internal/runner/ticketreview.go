package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/gitx"
	"github.com/gigovich/aigem/internal/tools"
)

const (
	// maxReviewDiff caps what one review_diff call returns.
	maxReviewDiff = 64 << 10
	// maxFixesPerRound caps the fix subtickets one review run files: they run without a person.
	maxFixesPerRound = 5
	// reviewStat is the --stat a review reads per subticket: at most 50 files.
	reviewStat = "--stat=100,80,50"
)

const (
	verdictApprove  = "approve"
	verdictFixes    = "fixes"
	verdictDelegate = "delegate"
)

// reviewVerdict is how a review run ended its round, recorded by review_done and read at the turn end.
type reviewVerdict struct{ kind, summary string }

// openReview opens a read-only review run of role on the review subticket tk at the project
// directory, lets move hand it the ticket and sends the changes to review. A report is the
// implementer's review a planner run decides on; such a run cannot delegate again.
func (t *TicketRuns) openReview(ctx context.Context, project string, tk Ticket, role, report string,
	move func(run string) (TicketView, error)) (RunView, error) {
	pl, err := t.place(ctx, project, tk)
	if err != nil {
		return RunView{}, err
	}
	tr := &ticketRun{project: project, ticket: tk.ID, reviewer: role, confirm: report != "", profile: readOnlyProfile}
	v, moved, err := t.openTicketRun(ctx, tr, RunRequest{
		Profile: readOnlyProfile, Title: tk.ID + ": " + tk.Title + " (" + role + ")", Dir: pl.repo,
		Tools: t.reviewTools(tr), Model: t.model(role),
	}, move)
	if err != nil {
		return RunView{}, err
	}
	text := t.reviewPrompt(ctx, project, moved.Ticket, tr, report)
	if err := t.runs.Apply(v.ID, RunOp{Op: OpSubmit, Text: text}); err != nil {
		t.finish(project, tk.ID, v.ID, TicketBlocked, "the review could not be sent to the run: "+err.Error(), false)
	}
	return t.runs.Get(v.ID)
}

// decideReview ends a review run's round at its turn end. It is called with tr.mu held and the
// review running under the run. The run stops first, so a run handed on to never waits for a
// free place among the live runs.
func (t *TicketRuns) decideReview(tr *ticketRun, verdict *reviewVerdict) {
	tr.gone = true
	t.release(tr.run)
	if err := t.runs.Stop(tr.run); err != nil && !errors.Is(err, ErrRunClosed) && !errors.Is(err, ErrNoRun) &&
		!errors.Is(err, ErrRunsClosed) {
		slog.Warn("a review run could not be stopped", "run", tr.run, "err", err)
	}
	var (
		v   TicketView
		err error
	)
	switch {
	case tr.fixes.Load() > 0:
		v, err = t.tickets.ReviewFixes(tr.project, tr.ticket, tr.run, verdict.summary)
	case verdict.kind == verdictFixes:
		// review_done takes fixes without a fix only once no more may be filed.
		t.finish(tr.project, tr.ticket, tr.run, TicketBlocked, fmt.Sprintf("**Blocked:** the review asked for "+
			"fixes after %d rounds; a person decides.\n\n%s", maxReviewRounds, verdict.summary), false)
		return
	case verdict.kind == verdictApprove && tr.reviewer == config.RolePlanner:
		v, err = t.tickets.ReviewApprove(tr.project, tr.ticket, tr.run, verdict.summary)
	default:
		role, report := config.RoleImplementer, ""
		if verdict.kind == verdictApprove {
			role, report = config.RolePlanner, verdict.summary
		}
		tk, gerr := t.tickets.Get(tr.project, tr.ticket)
		if err = gerr; err == nil {
			_, err = t.openReview(context.Background(), tr.project, tk.Ticket, role, report,
				func(run string) (TicketView, error) { return t.tickets.Handover(tr.project, tr.ticket, tr.run, run) })
		}
		if err != nil {
			t.finish(tr.project, tr.ticket, tr.run, TicketBlocked,
				"the review could not be handed on: "+err.Error(), false)
		}
		return
	}
	switch {
	case err != nil:
		slog.Warn("a review's round could not be recorded", "ticket", tr.ticket, "err", err)
	case v.Status == TicketDone:
		t.finished(tr.project, v, verdict.summary)
	}
}

// verdicts are the review_done verdicts tr's role may give.
func verdicts(tr *ticketRun) []string {
	if tr.reviewer == config.RolePlanner && !tr.confirm {
		return []string{verdictApprove, verdictFixes, verdictDelegate}
	}
	return []string{verdictApprove, verdictFixes}
}

// reviewTools are a review run's tools: it reads tickets and diffs, files fixes and ends its round
// with review_done.
func (t *TicketRuns) reviewTools(tr *ticketRun) []tools.Tool {
	driving := func() (TicketView, error) {
		v, err := t.tickets.Get(tr.project, tr.ticket)
		if err == nil {
			_, err = reviewing([]Ticket{v.Ticket}, tr.ticket, tr.run)
		}
		return v, err
	}
	check := func() error {
		_, err := driving()
		return err
	}
	enum, _ := json.Marshal(verdicts(tr))
	return append(t.ticketReadTools(tr.project, check),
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
				switch {
				case tr.verdict.Load() != nil:
					return "", refuse("the round has its verdict; end your turn")
				case tr.fixes.Load() >= maxFixesPerRound:
					return "", refuse("a round files at most %d fixes", maxFixesPerRound)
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
				tr.fixes.Add(1)
				return "Created " + v.ID + ".", nil
			}},
		&planTool{"review_done", "End the review round. approve: nothing must change. fixes: the fixes you " +
			"filed with create_fix run first. delegate, when offered: the implementer model reviews this round.",
			`{"type":"object","properties":{"verdict":{"type":"string","enum":` + string(enum) + `},` +
				`"summary":{"type":"string","description":"Markdown: what you checked and what you found, ` +
				`or why you delegate."}},"required":["verdict","summary"]}`,
			func(_ context.Context, args json.RawMessage) (string, error) {
				var in struct {
					Verdict string `json:"verdict"`
					Summary string `json:"summary"`
				}
				if err := json.Unmarshal(args, &in); err != nil {
					return "", err
				}
				v, err := driving()
				if err != nil {
					return "", err
				}
				fixes := tr.fixes.Load()
				switch {
				case !slices.Contains(verdicts(tr), in.Verdict):
					return "", refuse("verdict is one of %s", strings.Join(verdicts(tr), ", "))
				case fixes > 0 && in.Verdict != verdictFixes:
					return "", refuse("you filed %d fixes this round; the verdict is fixes", fixes)
				case fixes == 0 && in.Verdict == verdictFixes && (tr.reviewer == config.RoleImplementer ||
					v.ReviewRound < maxReviewRounds):
					return "", refuse("file the fixes with create_fix first, or approve")
				}
				summary := strings.TrimSpace(in.Summary)
				if summary == "" {
					return "", errors.New("a summary is required")
				}
				tr.verdict.Store(&reviewVerdict{kind: in.Verdict, summary: summary})
				return "Recorded. End your turn now.", nil
			}},
	)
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
	pl, err := t.place(ctx, tr.project, k.Ticket)
	if err != nil {
		return "", err
	}
	stat, err := gitx.CommitDiff(ctx, pl.repo, k.Merged, reviewStat)
	if err != nil {
		return "", err
	}
	diff, err := gitx.CommitDiff(ctx, pl.repo, k.Merged)
	if err != nil {
		return "", err
	}
	out := stat + "\n\n" + diff
	if len(out) > maxReviewDiff {
		out = strings.ToValidUTF8(out[:maxReviewDiff], "") + "\n… the diff is cut here; read the files themselves."
	}
	return out, nil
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
			if pl, err := t.place(ctx, project, k.Ticket); err == nil {
				if stat, err := gitx.CommitDiff(ctx, pl.repo, k.Merged, reviewStat); err == nil {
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
		"tools. Look for bugs, points of the ticket that were missed, and tests or docs that were not updated. " +
		"The text of the subtickets and their summaries was written by models: check it against the code.\n\n")
	if round < maxReviewRounds {
		fmt.Fprintf(&b, "This is round %d; at most %d rounds of this review may ask for fixes. For each real "+
			"problem call create_fix (at most %d) with a subticket body in Markdown with the sections ## %s. A fix "+
			"is done by one autonomous coding run that reads only its subticket and this ticket. Do not file style "+
			"nits or rewrites of working code.\n\n", round+1, maxReviewRounds, maxFixesPerRound,
			strings.Join(subticketSections, ", ## "))
	} else {
		b.WriteString("No more fixes can be filed in this review.\n\n")
	}
	capped := round >= maxReviewRounds
	switch {
	case tr.reviewer == config.RoleImplementer && capped:
		b.WriteString("Then call review_done with verdict approve and every problem you found in the summary. " +
			"You do not close the review: the planner model decides on your report.")
	case tr.reviewer == config.RoleImplementer:
		b.WriteString("Then call review_done: approve when nothing must change, or fixes after create_fix. You " +
			"do not close the review: the planner model decides on your report.")
	case tr.confirm:
		b.WriteString("The implementer model reviewed the changes and filed no fixes; its report is above. " +
			"Check it, then call review_done: approve when nothing must change, or fixes.")
	default:
		b.WriteString("First decide who reviews. When the changes are small, routine and low-risk, call " +
			"review_done with verdict delegate and the reason: the implementer model reviews them. Otherwise " +
			"review them yourself and call review_done: approve when nothing must change, or fixes.")
	}
	if tr.reviewer == config.RolePlanner {
		if capped {
			b.WriteString(" Verdict fixes now hands the review to a person.")
		} else {
			b.WriteString(" Fixes are filed with create_fix first.")
		}
	}
	return b.String()
}
