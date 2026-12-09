package runner

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/tools"
)

// reviewFixture is goal TCK-1 planned into TCK-2, whose run added notes.txt and merged, so the
// review TCK-3 is runnable.
func reviewFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, gitRepo(t, "main"))
	f.roleModels = map[string]string{config.RolePlanner: "x/plan", config.RoleImplementer: "x/impl"}
	goal := f.openTicket("goal")
	if _, err := f.tickets.StartPlan(f.project, goal, "RUN-90"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.create(f.project, NewTicket{Title: "Schema", Parent: goal}, "RUN-90"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.PlanReview(f.project, goal, "RUN-90", "One step."); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.Approve(f.project, goal); err != nil {
		t.Fatal(err)
	}
	f.script.then(call("write_file", `{"path":"notes.txt","content":"notes\n"}`), done("Added notes."), say("ok"))
	f.start("TCK-2")
	if v := f.next("TCK-2", 0); v.Status != TicketDone {
		t.Fatalf("TCK-2 = %s %q", v.Status, lastComment(v))
	}
	if r, _ := f.tickets.Get(f.project, "TCK-3"); !r.Review || !r.Runnable {
		t.Fatalf("review = %+v", r)
	}
	return f
}

func (f *fixture) tool(tr *ticketRun, name, args string) (string, error) {
	f.t.Helper()
	ts := f.tr.reviewTools(tr)
	i := slices.IndexFunc(ts, func(tl tools.Tool) bool { return tl.Name() == name })
	if i < 0 {
		return "", refuse("no tool %s", name)
	}
	return ts[i].Run(context.Background(), json.RawMessage(args))
}

func TestAnApprovedReviewRunsOnThePlannerModelAndClosesTheGoal(t *testing.T) {
	f := reviewFixture(t)
	f.script.then(call("review_done", `{"verdict":"approve","summary":"Fine."}`), say("ok"))
	v := f.start("TCK-3")
	got := f.next("TCK-3", 0)
	if got.Status != TicketDone || lastComment(got) != "Fine." {
		t.Fatalf("review = %s %q", got.Status, lastComment(got))
	}
	if g, _ := f.tickets.Get(f.project, "TCK-1"); g.Status != TicketDone {
		t.Errorf("goal = %s, want done", g.Status)
	}
	if f.asked[len(f.asked)-1] != "x/plan" {
		t.Errorf("runs asked for %q, want the planner model last", f.asked)
	}
	msg := f.firstMessage(v.ID)
	for _, want := range []string{"# TCK-1: goal", "### TCK-2: Schema (done)", "notes.txt", "Added notes.",
		"verdict delegate", "round 1"} {
		if !strings.Contains(msg, want) {
			t.Errorf("first message lacks %q:\n%s", want, msg)
		}
	}
	if rv, _ := f.runs.Get(v.ID); rv.Live {
		t.Error("the review run is still live")
	}
}

func TestFixesRunThenTheReviewRunsAgain(t *testing.T) {
	f := reviewFixture(t)
	f.script.then(call("create_fix", `{"title":"Fix notes",`+sections+`}`),
		call("review_done", `{"verdict":"fixes","summary":"One fix."}`), say("ok"))
	f.start("TCK-3")
	got := f.next("TCK-3", 0)
	if got.Status != TicketReady || got.ReviewRound != 1 || !slices.Contains(got.DependsOn, "TCK-4") || got.Runnable {
		t.Fatalf("review = %+v", got)
	}
	if fix, _ := f.tickets.Get(f.project, "TCK-4"); fix.Parent != "TCK-1" || !fix.Runnable {
		t.Errorf("fix = %+v", fix)
	}
}

func TestADelegatedReviewRunsOnTheImplementerAndThePlannerDecides(t *testing.T) {
	f := reviewFixture(t)
	f.script.then(call("review_done", `{"verdict":"delegate","summary":"Small change."}`), say("ok"),
		call("review_done", `{"verdict":"approve","summary":"Nothing found."}`), say("ok"),
		call("review_done", `{"verdict":"approve","summary":"Agreed."}`), say("ok"))
	f.start("TCK-3")
	got := f.next("TCK-3", 0)
	if got.Status != TicketDone || lastComment(got) != "Agreed." || len(got.Runs) != 3 {
		t.Fatalf("review = %s %q runs %v", got.Status, lastComment(got), got.Runs)
	}
	if want := []string{"x/plan", "x/impl", "x/plan"}; !slices.Equal(f.asked[len(f.asked)-3:], want) {
		t.Errorf("runs asked for %q, want %q at the end", f.asked, want)
	}
	if msg := f.firstMessage(got.Runs[1]); !strings.Contains(msg, "the planner model decides on your report") {
		t.Errorf("implementer's message:\n%s", msg)
	}
	if msg := f.firstMessage(got.Runs[2]); !strings.Contains(msg, "Nothing found.") ||
		strings.Contains(msg, "verdict delegate") {
		t.Errorf("confirm message:\n%s", msg)
	}
}

func TestEachReviewerHasItsOwnVerdicts(t *testing.T) {
	for _, c := range []struct {
		tr   *ticketRun
		want []string
	}{
		{&ticketRun{reviewer: config.RolePlanner}, []string{"approve", "fixes", "delegate"}},
		{&ticketRun{reviewer: config.RolePlanner, confirm: true}, []string{"approve", "fixes"}},
		{&ticketRun{reviewer: config.RoleImplementer}, []string{"approve", "fixes"}},
	} {
		if got := verdicts(c.tr); !slices.Equal(got, c.want) {
			t.Errorf("%+v may give %v, want %v", c.tr, got, c.want)
		}
	}
}

// running starts the review TCK-3 under a run id of its own and returns its ticketRun.
func (f *fixture) running(role, run string) *ticketRun {
	f.t.Helper()
	if _, err := f.tickets.Start(f.project, "TCK-3", run); err != nil {
		f.t.Fatal(err)
	}
	return &ticketRun{project: f.project, ticket: "TCK-3", run: run, reviewer: role}
}

func TestAVerdictThatContradictsTheFixesIsRefused(t *testing.T) {
	f := reviewFixture(t)
	tr := f.running(config.RolePlanner, "RUN-50")
	_, err := f.tool(tr, "review_done", `{"verdict":"fixes","summary":"x"}`)
	refusal(t, err, "file the fixes with create_fix first, or approve")
	_, err = f.tool(tr, "create_fix", `{"title":"Fix","body":"no sections"}`)
	if err == nil {
		t.Error("a fix without the sections was filed")
	}
	if _, err := f.tool(tr, "create_fix", `{"title":"Fix",`+sections+`}`); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"approve", "delegate"} {
		_, err = f.tool(tr, "review_done", `{"verdict":"`+v+`","summary":"x"}`)
		refusal(t, err, "you filed 1 fixes this round; the verdict is fixes")
	}
	other := &ticketRun{project: f.project, ticket: "TCK-3", run: "RUN-51", reviewer: config.RolePlanner}
	_, err = f.tool(other, "review_done", `{"verdict":"approve","summary":"x"}`)
	refusal(t, err, "TCK-3 is driven by another run")
}

func TestNoFixAfterTheVerdictAndAtMostFivePerRound(t *testing.T) {
	f := reviewFixture(t)
	tr := f.running(config.RolePlanner, "RUN-50")
	if _, err := f.tool(tr, "review_done", `{"verdict":"approve","summary":"ok"}`); err != nil {
		t.Fatal(err)
	}
	_, err := f.tool(tr, "create_fix", `{"title":"Late",`+sections+`}`)
	refusal(t, err, "the round has its verdict; end your turn")
	tr.verdict.Store(nil)
	tr.fixes.Store(maxFixesPerRound)
	_, err = f.tool(tr, "create_fix", `{"title":"Sixth",`+sections+`}`)
	refusal(t, err, "a round files at most 5 fixes")
}

func TestAnImplementerReviewWithFixesSendsTheReviewBack(t *testing.T) {
	f := reviewFixture(t)
	f.script.then(call("review_done", `{"verdict":"delegate","summary":"Small."}`), say("ok"),
		call("create_fix", `{"title":"Fix notes",`+sections+`}`),
		call("review_done", `{"verdict":"fixes","summary":"One fix."}`), say("ok"))
	f.start("TCK-3")
	got := f.next("TCK-3", 0)
	if got.Status != TicketReady || got.ReviewRound != 1 || lastComment(got) != "One fix." || len(got.Runs) != 2 {
		t.Fatalf("review = %s round %d %q runs %v", got.Status, got.ReviewRound, lastComment(got), got.Runs)
	}
}

func TestStoppingAReviewRunBlocksTheReview(t *testing.T) {
	f := reviewFixture(t)
	f.script.then(hold())
	v := f.start("TCK-3")
	waitUntil(t, func() bool { rv, _ := f.runs.Get(v.ID); return rv.Running })
	if err := f.tr.Stop(v.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.next("TCK-3", 0); got.Status != TicketBlocked || lastComment(got) != "stopped by a person" {
		t.Errorf("review = %s %q", got.Status, lastComment(got))
	}
}

func TestReviewDiffShowsWhatASubticketMerged(t *testing.T) {
	f := reviewFixture(t)
	tr := &ticketRun{project: f.project, ticket: "TCK-3", reviewer: config.RolePlanner}
	out, err := f.tr.reviewDiff(context.Background(), tr, "TCK-2")
	if err != nil || !strings.Contains(out, "notes.txt") || !strings.Contains(out, "+notes") {
		t.Errorf("diff = %q, %v", out, err)
	}
	_, err = f.tr.reviewDiff(context.Background(), tr, "TCK-3")
	refusal(t, err, "TCK-3 is not a subticket under review")
}

func TestTheRoundCapBlocksTheReview(t *testing.T) {
	f := reviewFixture(t)
	for range maxReviewRounds {
		if _, err := f.tickets.Start(f.project, "TCK-3", "RUN-50"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.tickets.ReviewFixes(f.project, "TCK-3", "RUN-50", "again"); err != nil {
			t.Fatal(err)
		}
	}
	f.script.then(call("create_fix", `{"title":"More",`+sections+`}`),
		call("review_done", `{"verdict":"fixes","summary":"Still broken."}`), say("ok"))
	v := f.start("TCK-3")
	got := f.next("TCK-3", maxReviewRounds)
	if got.Status != TicketBlocked || !strings.Contains(lastComment(got), "after 3 rounds") ||
		!strings.Contains(lastComment(got), "Still broken.") {
		t.Fatalf("review = %s %q", got.Status, lastComment(got))
	}
	if _, err := f.tickets.Get(f.project, "TCK-4"); err == nil {
		t.Error("a fix was filed past the cap")
	}
	if !strings.Contains(f.firstMessage(v.ID), "No more fixes can be filed") {
		t.Error("the run was not told the cap was reached")
	}
}

func TestARestartBlocksAReviewInFlight(t *testing.T) {
	f := reviewFixture(t)
	if _, err := f.tickets.Start(f.project, "TCK-3", "RUN-77"); err != nil {
		t.Fatal(err)
	}
	f.tr.Recover()
	if got, _ := f.tickets.Get(f.project, "TCK-3"); got.Status != TicketBlocked ||
		lastComment(got) != "the daemon restarted" {
		t.Errorf("after recovery = %s %q", got.Status, lastComment(got))
	}
}
