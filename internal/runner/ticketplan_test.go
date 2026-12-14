package runner

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gigovich/aigem/internal/llm"
	"github.com/gigovich/aigem/internal/uisession"
)

func (f *fixture) openTicket(title string) string {
	f.t.Helper()
	v, err := f.tickets.Create(f.project, NewTicket{Title: title, Body: "Plan " + title + "."})
	if err != nil {
		f.t.Fatal(err)
	}
	return v.ID
}

// autoTicket is an open ticket that auto-plans and auto-approves.
func (f *fixture) autoTicket(title string) string {
	f.t.Helper()
	v, err := f.tickets.Create(f.project, NewTicket{Title: title, Body: "Plan " + title + ".",
		AutoPlan: true, AutoApprove: true})
	if err != nil {
		f.t.Fatal(err)
	}
	return v.ID
}

func (f *fixture) plan(id string) RunView {
	f.t.Helper()
	v, err := f.tr.Plan(context.Background(), f.project, id)
	if err != nil {
		f.t.Fatalf("Plan %s: %v", id, err)
	}
	return v
}

// firstMessage is the first thing a run was told.
func (f *fixture) firstMessage(run string) string {
	f.t.Helper()
	evs, err := f.runs.Events(run, 0, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Kind == uisession.KindUserMessage {
			return ev.Text
		}
	}
	return ""
}

func TestAPlannerRunSplitsTheTicketAndHandsItToAPerson(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.openTicket("big goal")
	f.script.then(
		call("create_subticket", `{"title":"Schema",`+sections+`}`),
		call("create_subticket", `{"title":"Handler","dependsOn":["TCK-2"],`+sections+`}`),
		call("write_file", `{"path":"x.txt","content":"x"}`),
		call("plan_done", `{"summary":"Two steps."}`),
		say("Planned."),
	)
	v := f.plan(id)
	if v.TicketID != id || v.Mode != ModeAutonomous || v.Root != f.repo || v.Worktree != "" {
		t.Fatalf("run = %+v", v)
	}
	got := f.next(id, 0)
	if got.Status != TicketReview || lastComment(got) != "Two steps." || got.Progress == nil ||
		got.Progress.Total != 2 || !slices.Equal(got.Runs, []string{v.ID}) {
		t.Fatalf("ticket = %s %q %+v", got.Status, lastComment(got), got.Progress)
	}
	if k, _ := f.tickets.Get(f.project, "TCK-3"); k.Status != TicketOpen || k.By != "run "+v.ID ||
		!slices.Equal(k.DependsOn, []string{"TCK-2"}) {
		t.Errorf("draft = %+v", k)
	}
	if pathExists(filepath.Join(f.repo, "x.txt")) {
		t.Error("the planner wrote a file")
	}
	waitUntil(t, func() bool { rv, _ := f.runs.Get(v.ID); return !rv.Live })
	if msg := f.firstMessage(v.ID); !strings.Contains(msg, "# TCK-1: big goal") || !strings.Contains(msg, planRule) {
		t.Errorf("first message = %q", msg)
	}
	waitUntil(t, func() bool { return f.toldAbout("review: Two steps.") })
}

func TestAPlannerTurnAlwaysEndsInReview(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	ask := f.openTicket("ask")
	f.script.then(say("Should the API be versioned?"))
	f.plan(ask)
	if got := f.next(ask, 0); got.Status != TicketReview || lastComment(got) != "Should the API be versioned?" {
		t.Fatalf("without plan_done = %s %q", got.Status, lastComment(got))
	}

	broken := f.openTicket("broken")
	f.script.then(call("plan_done", `{"summary":"Done."}`), func(context.Context) (llm.Message, error) {
		return llm.Message{}, errors.New("the model is gone")
	})
	f.plan(broken)
	if got := f.next(broken, 0); got.Status != TicketReview ||
		!strings.HasPrefix(lastComment(got), "the turn ended with an error: ") {
		t.Fatalf("an error after plan_done = %s %q", got.Status, lastComment(got))
	}

	slow := f.openTicket("slow")
	f.script.then(hold())
	v := f.plan(slow)
	waitUntil(t, func() bool { return f.script.left() == 0 })
	if err := f.runs.Apply(v.ID, RunOp{Op: OpInterrupt}); err != nil {
		t.Fatal(err)
	}
	if got := f.next(slow, 0); got.Status != TicketReview || lastComment(got) != "interrupted" {
		t.Fatalf("interrupted = %s %q", got.Status, lastComment(got))
	}
}

func TestAPlannerThatAnswersEmptyIsSentOn(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.openTicket("quiet plan")
	f.script.then(say(""))
	f.script.then(call("create_subticket", `{"title":"Schema",`+sections+`}`),
		call("plan_done", `{"summary":"One step."}`), say("ok"))
	f.plan(id)
	if got := f.next(id, 0); got.Status != TicketReview || lastComment(got) != "One step." {
		t.Fatalf("ticket = %s %q", got.Status, lastComment(got))
	}

	mute := f.openTicket("mute plan")
	for range maxAutoContinues + 1 {
		f.script.then(say(""))
	}
	f.plan(mute)
	got := f.next(mute, 0)
	if c := lastComment(got); got.Status != TicketReview || !strings.Contains(c, "empty answer") ||
		f.script.left() != 0 {
		t.Fatalf("ticket = %s, %q, %d replies left", got.Status, c, f.script.left())
	}
}

// A paused planner keeps its role: the same run id over the repository with no
// worktree, the plan's tools, and the ticket left planning. The resume continues
// the plan in exactly one new turn - drafting and finishing it - and the turn
// ends the way a planner's turn always does: in review.
func TestAPausedPlannerResumesAndHandsThePlanToReview(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.openTicket("big goal")
	f.script.then(hold())
	v := f.plan(id)
	waitUntil(t, func() bool { return f.script.left() == 0 })

	if err := f.tr.Pause(v.ID); err != nil {
		t.Fatal(err)
	}
	rv, _ := f.runs.Get(v.ID)
	if rv.Status != RunPaused || rv.Live || rv.ID != v.ID || rv.TicketID != id || rv.Worktree != "" ||
		rv.Root != f.repo {
		t.Fatalf("run = %+v, want the same paused planner over the repository", rv)
	}
	got, _ := f.tickets.Get(f.project, id)
	if got.Status != TicketPlanning || len(got.Comments) != 0 || !slices.Equal(got.Runs, []string{v.ID}) {
		t.Fatalf("ticket = %s %v with %d comments, want it kept planning and untouched",
			got.Status, got.Runs, len(got.Comments))
	}
	time.Sleep(200 * time.Millisecond)
	if again, _ := f.tickets.Get(f.project, id); len(again.Comments) != 0 {
		t.Errorf("a late turn end wrote %q to a paused planner's ticket", lastComment(again))
	}

	// The resumed planner keeps its role's tools: it drafts a subticket and
	// finishes the plan, in one new turn over the saved conversation.
	f.script.then(
		call("create_subticket", `{"title":"Schema",`+sections+`}`),
		call("plan_done", `{"summary":"Two steps."}`),
		say("Planned."),
	)
	back, err := f.tr.Resume(context.Background(), v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.ID != v.ID || back.TicketID != id || back.Root != f.repo || !back.Live {
		t.Fatalf("resumed planner = %+v, want the same run live again", back)
	}
	got = f.next(id, 0)
	if got.Status != TicketReview || lastComment(got) != "Two steps." || got.Progress == nil ||
		got.Progress.Total != 1 || !slices.Equal(got.Runs, []string{v.ID}) {
		t.Fatalf("ticket = %s %q %+v runs %v", got.Status, lastComment(got), got.Progress, got.Runs)
	}
	if k, _ := f.tickets.Get(f.project, "TCK-2"); k.Status != TicketOpen || k.By != "run "+v.ID {
		t.Errorf("draft = %+v", k)
	}
	waitUntil(t, func() bool { rv, _ := f.runs.Get(v.ID); return !rv.Live })

	evs, err := f.runs.Events(v.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	starts := 0
	var told []string
	for _, ev := range evs {
		switch ev.Kind {
		case uisession.KindTurnStart:
			starts++
		case uisession.KindUserMessage:
			told = append(told, ev.Text)
		}
	}
	if starts != 2 {
		t.Errorf("the planner had %d turns, want the interrupted one and exactly one resumed", starts)
	}
	if len(told) != 2 || !strings.Contains(told[0], "# "+id) || !strings.Contains(told[0], planRule) {
		t.Errorf("the planner's conversation = %q, want its own first message kept", told)
	}
	if len(told) == 2 && (!strings.Contains(told[1], "paused and resumed") || strings.Contains(told[1], planRule)) {
		t.Errorf("the resume message = %q, want one word of continuation and no replayed start", told[1])
	}
	waitUntil(t, func() bool { return f.toldAbout("review: Two steps.") })
}

func TestPlanRefusesATicketThatCannotBePlanned(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, gitRepo(t, "main"))
	goal := f.openTicket("goal")
	kid, err := f.tickets.Create(f.project, NewTicket{Title: "kid", Parent: goal})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.tr.Plan(ctx, f.project, kid.ID)
	refusal(t, err, "TCK-2 is a subticket; only a top-level ticket is planned")
	_, err = f.tr.Plan(ctx, f.project, goal)
	refusal(t, err, "TCK-1 already has subtickets")
	ready := f.ready("ready")
	_, err = f.tr.Plan(ctx, f.project, ready)
	refusal(t, err, "TCK-3 is ready, not open")

	f.script.then(say("Stuck."))
	run := f.start(ready)
	f.next(ready, 0)
	if _, err := f.tickets.Update(f.project, ready, TicketPatch{Status: ptr(TicketOpen)}); err != nil {
		t.Fatal(err)
	}
	_, err = f.tr.Plan(ctx, f.project, ready)
	refusal(t, err, ready+" has a live run "+run.ID+"; stop it first")

	out, err := f.tickets.Create(f.project, NewTicket{Repo: "../elsewhere", Title: "outside"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.tr.Plan(ctx, f.project, out.ID)
	refusal(t, err, `"../elsewhere" is not a repository of this project`)
}

func TestTwoPlanClicksOpenOnePlanner(t *testing.T) {
	f := newFixture(t, t.TempDir())
	id := f.openTicket("goal")
	f.script.then(hold())
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() { _, errs[i] = f.tr.Plan(context.Background(), f.project, id) })
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("plans = %v, want exactly one to start", errs)
	}
	refused := errs[0]
	if refused == nil {
		refused = errs[1]
	}
	refusal(t, refused, "TCK-1 is planning, not open")
	if got, _ := f.tickets.Get(f.project, id); len(got.Runs) != 1 {
		t.Errorf("runs = %v, want one", got.Runs)
	}
	if n := len(f.runs.List()); n != 1 {
		t.Errorf("%d runs are left, want the planner only", n)
	}
}

func TestThePlannerPromptCarriesTheTicketRepositoriesDraftAndRule(t *testing.T) {
	got := planPrompt(Ticket{ID: "TCK-1", Title: "goal", Body: "Make it fast.",
		Comments: []Comment{{By: "you", Text: "Split it in two."}}}, nil,
		[]TicketView{{Ticket: Ticket{ID: "TCK-2", Repo: "api", Title: "Schema"}},
			{Ticket: Ticket{ID: "TCK-3", Title: "Handler", DependsOn: []string{"TCK-2"}}}},
		[]Repository{{Dir: "/p"}, {Name: "api", Dir: "/p/api"}})
	for _, want := range []string{
		"# TCK-1: goal", "Make it fast.", "you: Split it in two.", "## Repositories",
		`- "" (the project directory)`, "- api\n", "## Your draft", "- TCK-2: Schema (repo api)\n",
		"- TCK-3: Handler (waits for TCK-2)\n", planRule,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the prompt lacks %q:\n%s", want, got)
		}
	}
	if first := planPrompt(Ticket{ID: "TCK-1", Title: "goal"}, nil, nil, nil); strings.Contains(first, "## Your draft") {
		t.Errorf("a first plan has a draft section:\n%s", first)
	}
}

// planned plans a ticket into one subticket "Schema" (TCK-2 when it is the first ticket) and
// waits for review.
func (f *fixture) planned(id string) RunView {
	f.t.Helper()
	f.script.then(call("create_subticket", `{"title":"Schema",`+sections+`}`),
		call("plan_done", `{"summary":"One step."}`), say("ok"))
	v := f.plan(id)
	f.next(id, 0)
	f.idle(v.ID)
	return v
}

func TestApproveMakesTheDraftReady(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.openTicket("goal")
	f.planned(id)
	got, err := f.tr.Approve(f.project, id)
	if err != nil || got.Status != TicketReady {
		t.Fatalf("approve = %s, %v", got.Status, err)
	}
	if k, _ := f.tickets.Get(f.project, "TCK-2"); k.Status != TicketReady || !k.Runnable {
		t.Errorf("subticket = %s runnable %v, want ready and runnable", k.Status, k.Runnable)
	}
	time.Sleep(200 * time.Millisecond)
	if again, _ := f.tickets.Get(f.project, id); len(again.Comments) != 1 || again.Status != TicketReady {
		t.Errorf("a late turn end changed the ticket: %s %q", again.Status, lastComment(again))
	}
	_, err = f.tr.Approve(f.project, id)
	refusal(t, err, "TCK-1 is ready, not in review")
}

func TestRejectDeletesTheDraftAndOpensTheTicket(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.openTicket("goal")
	f.planned(id)
	got, err := f.tr.Reject(f.project, id, "too big")
	if err != nil || got.Status != TicketOpen || got.Progress != nil || lastComment(got) != "Plan rejected: too big" {
		t.Fatalf("reject = %+v, %v", got, err)
	}
	if _, err := f.tickets.Get(f.project, "TCK-2"); !errors.Is(err, ErrNoTicket) {
		t.Errorf("the draft after reject = %v", err)
	}
	f.script.then(say("Again?"))
	f.plan(id)
	if again := f.next(id, 2); again.Status != TicketReview || len(again.Runs) != 2 {
		t.Errorf("a second plan = %s with runs %v", again.Status, again.Runs)
	}
}

func TestThePlanReachingReviewClosesThePlannerSession(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.openTicket("goal")
	v := f.planned(id)
	waitUntil(t, func() bool { rv, _ := f.runs.Get(v.ID); return !rv.Live })
	if err := f.runs.Apply(v.ID, RunOp{Op: OpSubmit, Text: "go on"}); !errors.Is(err, ErrRunClosed) {
		t.Errorf("a message to the planner in review = %v, want ErrRunClosed", err)
	}
}

func TestATurnAfterTheReviewDoesNotTakeThePlanBack(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.openTicket("goal")
	f.script.then(hold())
	v := f.plan(id)
	waitUntil(t, func() bool { rv, _ := f.runs.Get(v.ID); return rv.Running && f.script.left() == 0 })
	f.tr.mu.Lock()
	tr := f.tr.byRun[v.ID]
	f.tr.mu.Unlock()
	f.turn(tr, uisession.Event{Kind: uisession.KindTurnEnd, Text: "Planned."})
	f.turn(tr, uisession.Event{Kind: uisession.KindTurnStart})
	if err := f.tr.Stop(v.ID); !errors.Is(err, ErrRunClosed) {
		t.Errorf("stop after review = %v, want ErrRunClosed", err)
	}
	time.Sleep(200 * time.Millisecond)
	if got, _ := f.tickets.Get(f.project, id); got.Status != TicketReview || len(got.Comments) != 1 ||
		lastComment(got) != "Planned." {
		t.Fatalf("ticket = %s %+v, want review with the plan's comment only", got.Status, got.Comments)
	}
}

func TestReviseOpensANewPlannerWithTheDraftAndTheFeedback(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.openTicket("goal")
	f.planned(id)
	f.script.then(call("create_subticket", `{"title":"Handler","dependsOn":["TCK-2"],`+sections+`}`),
		call("plan_done", `{"summary":"Two steps."}`), say("ok"))
	if _, err := f.tr.Revise(context.Background(), f.project, id, "Add the handler."); err != nil {
		t.Fatal(err)
	}
	got := f.next(id, 2)
	if got.Status != TicketReview || lastComment(got) != "Two steps." || got.Progress == nil ||
		got.Progress.Total != 2 || len(got.Runs) != 2 {
		t.Fatalf("after revise = %s %q %+v runs %v", got.Status, lastComment(got), got.Progress, got.Runs)
	}
	msg := f.firstMessage(got.Runs[1])
	for _, want := range []string{"## Your draft", "- TCK-2: Schema", "you: Add the handler.", planRule} {
		if !strings.Contains(msg, want) {
			t.Errorf("the new planner's first message lacks %q:\n%s", want, msg)
		}
	}
	_, err := f.tr.Revise(context.Background(), f.project, f.openTicket("other"), "x")
	refusal(t, err, "is open, not in review")
}

func TestStopDeleteAndRestartLeaveThePlanInReview(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	stopped := f.openTicket("stopped")
	f.script.then(call("create_subticket", `{"title":"Schema",`+sections+`}`), hold())
	v := f.plan(stopped)
	waitUntil(t, func() bool {
		_, err := f.tickets.Get(f.project, "TCK-2")
		rv, _ := f.runs.Get(v.ID)
		return err == nil && rv.Running && f.script.left() == 0
	})
	if err := f.tr.Stop(v.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := f.tickets.Get(f.project, stopped)
	if got.Status != TicketReview || len(got.Comments) != 1 || lastComment(got) != "stopped by a person" ||
		got.Progress == nil || got.Progress.Total != 1 {
		t.Fatalf("stopped = %s %v %+v", got.Status, got.Comments, got.Progress)
	}
	time.Sleep(200 * time.Millisecond)
	if again, _ := f.tickets.Get(f.project, stopped); len(again.Comments) != 1 {
		t.Errorf("a late turn end wrote %q", lastComment(again))
	}

	deleted := f.openTicket("deleted")
	f.script.then(hold())
	v = f.plan(deleted)
	waitUntil(t, func() bool { rv, _ := f.runs.Get(v.ID); return rv.Running })
	if err := f.tr.Remove(v.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.tickets.Get(f.project, deleted); got.Status != TicketReview ||
		lastComment(got) != "the run was deleted" {
		t.Fatalf("deleted = %s %q", got.Status, lastComment(got))
	}

	restarted := f.openTicket("restarted")
	if _, err := f.tickets.StartPlan(f.project, restarted, "RUN-9"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.create(f.project, NewTicket{Title: "kept", Parent: restarted}, "RUN-9"); err != nil {
		t.Fatal(err)
	}
	f.tr.Recover()
	got, _ = f.tickets.Get(f.project, restarted)
	if got.Status != TicketReview || lastComment(got) != "the daemon restarted" || got.Progress == nil ||
		got.Progress.Total != 1 {
		t.Fatalf("restarted = %s %q %+v", got.Status, lastComment(got), got.Progress)
	}
}

func TestThePlanRuleAsksForEverySectionTheToolChecks(t *testing.T) {
	for _, s := range subticketSections {
		if !strings.Contains(planRule, "`## "+s+"`") {
			t.Errorf("planRule does not ask for ## %s", s)
		}
	}
}

func TestPlanRuleHasNoSizeLimits(t *testing.T) {
	for _, s := range []string{"small context", "150", "400", "words"} {
		if strings.Contains(planRule, s) {
			t.Errorf("planRule still has %q", s)
		}
	}
}

// autoPlanned plans an auto-approving ticket into "Schema" (TCK-2) and "Handler" waiting for it
// (TCK-3) with plan_done, and waits for the review.
func (f *fixture) autoPlanned(id string) RunView {
	f.t.Helper()
	f.script.then(
		call("create_subticket", `{"title":"Schema",`+sections+`}`),
		call("create_subticket", `{"title":"Handler","dependsOn":["TCK-2"],`+sections+`}`),
		call("plan_done", `{"summary":"Two steps."}`), say("ok"))
	v := f.plan(id)
	f.next(id, 0)
	f.idle(v.ID)
	return v
}

func TestACompletedPlanIsAutoApprovedWhenTheTicketSaysSo(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.autoTicket("goal")
	v := f.autoPlanned(id)
	got := f.next(id, 0)
	if got.Status != TicketReady || lastComment(got) != "Two steps." {
		t.Fatalf("ticket = %s %q, want ready with the plan's comment", got.Status, lastComment(got))
	}
	kid, _ := f.tickets.Get(f.project, "TCK-2")
	if kid.Status != TicketReady || !kid.Runnable {
		t.Errorf("Schema = %s runnable %v, want ready and runnable", kid.Status, kid.Runnable)
	}
	// Handler waits for Schema, so it is ready but not runnable: the execution queue starts
	// only the tickets whose waits are done.
	handler, _ := f.tickets.Get(f.project, "TCK-3")
	if handler.Status != TicketReady || handler.Runnable {
		t.Errorf("Handler = %s runnable %v, want ready and not runnable", handler.Status, handler.Runnable)
	}
	waitUntil(t, func() bool { rv, _ := f.runs.Get(v.ID); return !rv.Live })
	if err := f.runs.Apply(v.ID, RunOp{Op: OpSubmit, Text: "go on"}); !errors.Is(err, ErrRunClosed) {
		t.Errorf("a message to the auto-approved planner = %v, want ErrRunClosed", err)
	}
	if !f.toldAbout("ready: Two steps.") {
		t.Error("the auto-approval was not announced")
	}
}

func TestAutoApproveReadsTheMarkAtTheEndOfThePlan(t *testing.T) {
	// A person turns auto-approve on while the plan runs: the plan is approved. The ticket
	// auto-plans but does not auto-approve yet; auto-approve needs auto-plan.
	f := newFixture(t, gitRepo(t, "main"))
	created, err := f.tickets.Create(f.project, NewTicket{Title: "goal", Body: "Plan goal.", AutoPlan: true})
	if err != nil {
		f.t.Fatal(err)
	}
	id := created.ID
	f.script.then(
		func(ctx context.Context) (llm.Message, error) {
			if _, err := f.tickets.Update(f.project, id, TicketPatch{AutoApprove: ptr(true)}); err != nil {
				return llm.Message{}, err
			}
			return call("create_subticket", `{"title":"Schema",`+sections+`}`)(ctx)
		},
		call("plan_done", `{"summary":"One step."}`), say("ok"))
	v := f.plan(id)
	f.idle(v.ID)
	if got := f.next(id, 0); got.Status != TicketReady {
		t.Errorf("turned on during planning = %s, want ready", got.Status)
	}
	waitUntil(t, func() bool { rv, _ := f.runs.Get(v.ID); return !rv.Live })

	// A person turns it off while the plan runs: the plan waits for a person.
	f2 := newFixture(t, gitRepo(t, "main"))
	id2 := f2.autoTicket("goal")
	f2.script.then(
		func(ctx context.Context) (llm.Message, error) {
			if _, err := f2.tickets.Update(f2.project, id2, TicketPatch{AutoApprove: ptr(false)}); err != nil {
				return llm.Message{}, err
			}
			return call("create_subticket", `{"title":"Schema",`+sections+`}`)(ctx)
		},
		call("plan_done", `{"summary":"One step."}`), say("ok"))
	v2 := f2.plan(id2)
	f2.idle(v2.ID)
	f2.idle(v2.ID)
	if got := f2.next(id2, 0); got.Status != TicketReview || lastComment(got) != "One step." {
		t.Errorf("turned off during planning = %s %q, want review", got.Status, lastComment(got))
	}
	waitUntil(t, func() bool { rv, _ := f2.runs.Get(v2.ID); return !rv.Live })
	if k, _ := f2.tickets.Get(f2.project, "TCK-2"); k.Status != TicketOpen {
		t.Errorf("the draft = %s, want open under review", k.Status)
	}
}

func TestAnUnfinishedPlanWaitsForAPersonEvenWhenAutoApproveIsOn(t *testing.T) {
	// A partial draft without plan_done.
	f := newFixture(t, gitRepo(t, "main"))
	id := f.autoTicket("goal")
	f.script.then(call("create_subticket", `{"title":"Schema",`+sections+`}`), say("Part of the plan."))
	f.plan(id)
	if got := f.next(id, 0); got.Status != TicketReview || lastComment(got) != "Part of the plan." {
		t.Fatalf("a partial draft = %s %q, want review", got.Status, lastComment(got))
	}
	if k, _ := f.tickets.Get(f.project, "TCK-2"); k.Status != TicketOpen {
		t.Errorf("the draft = %s, want open under review", k.Status)
	}

	// An empty plan: plan_done, but no subticket was created.
	f2 := newFixture(t, gitRepo(t, "main"))
	id2 := f2.autoTicket("empty")
	f2.script.then(call("plan_done", `{"summary":"Nothing to split."}`), say("ok"))
	f2.plan(id2)
	if got := f2.next(id2, 0); got.Status != TicketReview || lastComment(got) != "Nothing to split." {
		t.Fatalf("an empty plan = %s %q, want review", got.Status, lastComment(got))
	}

	// An interrupted turn, even after plan_done.
	f3 := newFixture(t, gitRepo(t, "main"))
	id3 := f3.autoTicket("interrupted")
	f3.script.then(call("create_subticket", `{"title":"Schema",`+sections+`}`),
		call("plan_done", `{"summary":"One step."}`), hold())
	v3 := f3.plan(id3)
	waitUntil(t, func() bool { rv, _ := f3.runs.Get(v3.ID); return rv.Running && f3.script.left() == 0 })
	if err := f3.runs.Apply(v3.ID, RunOp{Op: OpInterrupt}); err != nil {
		t.Fatal(err)
	}
	if got := f3.next(id3, 0); got.Status != TicketReview || lastComment(got) != "interrupted" {
		t.Fatalf("interrupted = %s %q, want review", got.Status, lastComment(got))
	}
	if k, _ := f3.tickets.Get(f3.project, "TCK-2"); k.Status != TicketOpen {
		t.Errorf("the draft = %s, want open under review", k.Status)
	}
}
