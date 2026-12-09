package runner

import (
	"slices"
	"testing"
)

// approvedPlan is goal TCK-1 with subtickets TCK-2 and TCK-3 (TCK-3 waits for TCK-2), planned by
// RUN-1 and approved, so TCK-4 is its review.
func approvedPlan(t *testing.T) *Tickets {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts, _ := newTestTickets(t, t.TempDir())
	goal := mustCreate(t, ts, NewTicket{Title: "goal"})
	if _, err := ts.StartPlan("PRJ-1", goal.ID, "RUN-1"); err != nil {
		t.Fatal(err)
	}
	a, err := ts.create("PRJ-1", NewTicket{Title: "a", Parent: goal.ID}, "RUN-1")
	if err != nil {
		t.Fatal(err)
	}
	b := NewTicket{Title: "b", Parent: goal.ID, DependsOn: []string{a.ID}}
	if _, err := ts.create("PRJ-1", b, "RUN-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.PlanReview("PRJ-1", goal.ID, "RUN-1", "Two steps."); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Approve("PRJ-1", goal.ID); err != nil {
		t.Fatal(err)
	}
	return ts
}

func get(t *testing.T, ts *Tickets, id string) TicketView {
	t.Helper()
	v, err := ts.Get("PRJ-1", id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// finishAs runs id under run and leaves it with status.
func finishAs(t *testing.T, ts *Tickets, id, run, status string) {
	t.Helper()
	if _, err := ts.Start("PRJ-1", id, run); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Finish("PRJ-1", id, run, status, "", false, ""); err != nil {
		t.Fatal(err)
	}
}

func TestApproveAddsAReviewThatWaitsForEverySubticket(t *testing.T) {
	ts := approvedPlan(t)
	r := get(t, ts, "TCK-4")
	if !r.Review || r.Title != "Review: goal" || r.Repo != "" || r.Parent != "TCK-1" || r.Status != TicketReady ||
		r.By != "aigem" || !slices.Equal(r.DependsOn, []string{"TCK-2", "TCK-3"}) || r.Runnable {
		t.Fatalf("review = %+v", r)
	}
	if g := get(t, ts, "TCK-1"); g.Status != TicketReady || g.Progress.Total != 3 {
		t.Errorf("goal = %s %+v", g.Status, g.Progress)
	}
}

func TestTheReviewRunsOnceItsSubticketsAreDoneOrClosed(t *testing.T) {
	ts := approvedPlan(t)
	finishAs(t, ts, "TCK-2", "RUN-2", TicketDone)
	if _, err := ts.Update("PRJ-1", "TCK-3", TicketPatch{Status: ptr(TicketClosed)}); err != nil {
		t.Fatal(err)
	}
	if r := get(t, ts, "TCK-4"); !r.Runnable {
		t.Errorf("review = %s, want runnable once its subtickets are done or closed", r.Status)
	}
}

func TestASubticketAddedAfterApprovalJoinsTheReview(t *testing.T) {
	ts := approvedPlan(t)
	c := mustCreate(t, ts, NewTicket{Title: "c", Parent: "TCK-1"})
	if r := get(t, ts, "TCK-4"); !slices.Equal(r.DependsOn, []string{"TCK-2", "TCK-3", c.ID}) {
		t.Fatalf("review waits for %v", r.DependsOn)
	}

	finishAs(t, ts, "TCK-2", "RUN-2", TicketDone)
	finishAs(t, ts, "TCK-3", "RUN-3", TicketDone)
	if _, err := ts.Update("PRJ-1", c.ID, TicketPatch{Status: ptr(TicketClosed)}); err != nil {
		t.Fatal(err)
	}
	finishAs(t, ts, "TCK-4", "RUN-4", TicketDone)
	mustCreate(t, ts, NewTicket{Title: "d", Parent: "TCK-1"})
	if r := get(t, ts, "TCK-4"); r.Status != TicketReady || !slices.Contains(r.DependsOn, "TCK-6") {
		t.Errorf("a done review after a new subticket = %s waiting for %v, want ready", r.Status, r.DependsOn)
	}
}

func TestDeletingASubticketDropsItFromTheReview(t *testing.T) {
	ts := approvedPlan(t)
	if err := ts.Delete("PRJ-1", "TCK-3"); err != nil {
		t.Fatal(err)
	}
	if r := get(t, ts, "TCK-4"); !slices.Equal(r.DependsOn, []string{"TCK-2"}) {
		t.Errorf("review waits for %v, want [TCK-2]", r.DependsOn)
	}
	err := ts.Delete("PRJ-1", "TCK-2")
	if err != nil {
		t.Fatal(err)
	}
	if r := get(t, ts, "TCK-4"); len(r.DependsOn) != 0 {
		t.Errorf("review waits for %v, want nothing", r.DependsOn)
	}
}

func TestUnblockingAReviewResetsItsRounds(t *testing.T) {
	ts := reviewReady(t)
	exhaustRounds(t, ts, "PRJ-1", "TCK-4", "RUN-4")
	if _, err := ts.Start("PRJ-1", "TCK-4", "RUN-4"); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Finish("PRJ-1", "TCK-4", "RUN-4", TicketBlocked, "cap", false, ""); err != nil {
		t.Fatal(err)
	}
	if r := get(t, ts, "TCK-4"); r.ReviewRound != maxReviewRounds {
		t.Fatalf("rounds = %d", r.ReviewRound)
	}
	if r, err := ts.Update("PRJ-1", "TCK-4", TicketPatch{Status: ptr(TicketReady)}); err != nil || r.ReviewRound != 0 {
		t.Errorf("unblocked review = %d rounds, %v; want 0", r.ReviewRound, err)
	}
}

// reviewReady is an approved plan whose subtickets are done, so its review TCK-4 is runnable.
func reviewReady(t *testing.T) *Tickets {
	t.Helper()
	ts := approvedPlan(t)
	finishAs(t, ts, "TCK-2", "RUN-2", TicketDone)
	finishAs(t, ts, "TCK-3", "RUN-3", TicketDone)
	return ts
}

// reviewRunning is reviewReady with the review running under RUN-4.
func reviewRunning(t *testing.T) *Tickets {
	t.Helper()
	ts := reviewReady(t)
	if _, err := ts.Start("PRJ-1", "TCK-4", "RUN-4"); err != nil {
		t.Fatal(err)
	}
	return ts
}

// exhaustRounds runs the ready review id through every round of fixes it may ask for under run.
func exhaustRounds(t *testing.T, ts *Tickets, project, id, run string) {
	t.Helper()
	for range maxReviewRounds {
		if _, err := ts.Start(project, id, run); err != nil {
			t.Fatal(err)
		}
		if _, err := ts.ReviewFixes(project, id, run, "again"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAFixJoinsTheReviewReady(t *testing.T) {
	ts := reviewRunning(t)
	fix, err := ts.AddFix("PRJ-1", "TCK-4", "RUN-4", NewTicket{Title: "fix it", Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if fix.Parent != "TCK-1" || fix.Status != TicketReady || fix.By != "run RUN-4" || !fix.Runnable {
		t.Errorf("fix = %+v", fix)
	}
	if r := get(t, ts, "TCK-4"); r.Status != TicketRunning || !slices.Contains(r.DependsOn, fix.ID) {
		t.Errorf("review = %s waiting for %v", r.Status, r.DependsOn)
	}
}

func TestOnlyTheDrivingRunMovesAReview(t *testing.T) {
	ts := reviewRunning(t)
	_, err := ts.AddFix("PRJ-1", "TCK-4", "RUN-9", NewTicket{Title: "x"})
	refusal(t, err, "TCK-4 is driven by another run")
	_, err = ts.ReviewApprove("PRJ-1", "TCK-2", "RUN-2", "ok")
	refusal(t, err, "TCK-2 is not a review")
	_, err = ts.Handover("PRJ-1", "TCK-4", "RUN-9", "RUN-5")
	refusal(t, err, "TCK-4 is driven by another run")
}

func TestFixesSendTheReviewBackAndCountTheRound(t *testing.T) {
	ts := reviewRunning(t)
	fix, err := ts.AddFix("PRJ-1", "TCK-4", "RUN-4", NewTicket{Title: "fix it"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := ts.ReviewFixes("PRJ-1", "TCK-4", "RUN-4", "One fix.")
	if err != nil || r.Status != TicketReady || r.ReviewRound != 1 || r.Runnable || lastComment(r) != "One fix." {
		t.Fatalf("review = %+v, %v", r, err)
	}
	finishAs(t, ts, fix.ID, "RUN-6", TicketDone)
	if r := get(t, ts, "TCK-4"); !r.Runnable {
		t.Error("the review does not run again once its fix is done")
	}
}

func TestTheFourthRoundTakesNoFix(t *testing.T) {
	ts := reviewReady(t)
	exhaustRounds(t, ts, "PRJ-1", "TCK-4", "RUN-4")
	if _, err := ts.Start("PRJ-1", "TCK-4", "RUN-4"); err != nil {
		t.Fatal(err)
	}
	_, err := ts.AddFix("PRJ-1", "TCK-4", "RUN-4", NewTicket{Title: "more"})
	refusal(t, err, "TCK-4 has had 3 rounds of fixes; a person decides now")
}

func TestApproveClosesTheReviewAndTheParent(t *testing.T) {
	ts := reviewRunning(t)
	if r, err := ts.ReviewApprove("PRJ-1", "TCK-4", "RUN-4", "Looks right."); err != nil || r.Status != TicketDone {
		t.Fatalf("review = %+v, %v", r, err)
	}
	if g := get(t, ts, "TCK-1"); g.Status != TicketDone {
		t.Errorf("goal = %s, want done", g.Status)
	}
}

func TestApproveWithANewSiblingWaits(t *testing.T) {
	ts := reviewRunning(t)
	mustCreate(t, ts, NewTicket{Title: "late", Parent: "TCK-1"})
	if r, err := ts.ReviewApprove("PRJ-1", "TCK-4", "RUN-4", "ok"); err != nil || r.Status != TicketReady {
		t.Fatalf("review = %s, %v; want ready for the new subticket", r.Status, err)
	}
	if g := get(t, ts, "TCK-1"); g.Status == TicketDone {
		t.Error("the goal closed with an unreviewed subticket")
	}
}

func TestNothingWaitsForAReview(t *testing.T) {
	ts := reviewRunning(t)
	_, err := ts.AddFix("PRJ-1", "TCK-4", "RUN-4", NewTicket{Title: "fix", DependsOn: []string{"TCK-4"}})
	refusal(t, err, "TCK-4 is a review; nothing waits for it")
	_, err = ts.Create("PRJ-1", NewTicket{Title: "late", Parent: "TCK-1", DependsOn: []string{"TCK-4"}})
	refusal(t, err, "TCK-4 is a review; nothing waits for it")
}

func TestHandoverKeepsTheReviewRunning(t *testing.T) {
	ts := reviewRunning(t)
	r, err := ts.Handover("PRJ-1", "TCK-4", "RUN-4", "RUN-5")
	if err != nil || r.Status != TicketRunning || !lastRun(r.Ticket, "RUN-5") {
		t.Fatalf("handover = %+v, %v", r, err)
	}
}
