package runner

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestTickets(t *testing.T, dir string) (*Tickets, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var told []string
	tickets := NewTickets(TicketsConfig{
		Dir: dir,
		Notify: func(project string, v TicketView) {
			mu.Lock()
			told = append(told, project+"/"+v.ID)
			mu.Unlock()
		},
		Now: func() time.Time { return time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC) },
	})
	return tickets, &told
}

func mustCreate(t *testing.T, ts *Tickets, n NewTicket) TicketView {
	t.Helper()
	v, err := ts.Create("PRJ-1", n)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func ptr[T any](v T) *T { return &v }

func TestTicketsSurviveARestartAndIdsAreNeverReused(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	ts, _ := newTestTickets(t, dir)
	mustCreate(t, ts, NewTicket{Title: "one", By: "you"})
	two := mustCreate(t, ts, NewTicket{Title: "two", By: "you"})
	if err := ts.Delete("PRJ-1", two.ID); err != nil {
		t.Fatal(err)
	}

	again, _ := newTestTickets(t, dir)
	list, err := again.List("PRJ-1")
	if err != nil || len(list) != 1 || list[0].Title != "one" || list[0].Status != TicketOpen {
		t.Fatalf("after restart = %+v, %v", list, err)
	}
	if three := mustCreate(t, again, NewTicket{Title: "three", By: "you"}); three.ID != "TCK-3" {
		t.Errorf("next id = %s, want TCK-3 (TCK-2 was deleted, not free)", three.ID)
	}
	if _, err := os.Stat(filepath.Join(dir, "projects", "PRJ-1", "tickets.json")); err != nil {
		t.Errorf("tickets file: %v", err)
	}
}

func TestABadProjectIdNeverReachesTheFileSystem(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newTestTickets(t, dir)
	for _, id := range []string{"", "../x", "PRJ-1/..", "PRJ-x", "PRJ-01", "TCK-1"} {
		if _, err := ts.Create(id, NewTicket{Title: "t"}); !errors.Is(err, ErrNoProject) {
			t.Errorf("project %q = %v, want ErrNoProject", id, err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("state dir has %v, want nothing written", entries)
	}
}

func TestSubticketsDriveTheParentAndBothAreAnnounced(t *testing.T) {
	ts, told := newTestTickets(t, "")
	parent := mustCreate(t, ts, NewTicket{Title: "goal", By: "you"})
	a := mustCreate(t, ts, NewTicket{Title: "a", Parent: parent.ID, By: "run RUN-7"})
	b := mustCreate(t, ts, NewTicket{Title: "b", Parent: parent.ID, DependsOn: []string{a.ID}})

	_, err := ts.Create("PRJ-1", NewTicket{Title: "deep", Parent: a.ID})
	refusal(t, err, "cannot have subtickets")
	_, err = ts.Update("PRJ-1", parent.ID, TicketPatch{Status: ptr(TicketReady)})
	refusal(t, err, "follows its subtickets")

	*told = nil
	if _, err := ts.Update("PRJ-1", a.ID, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		t.Fatal(err)
	}
	if len(*told) != 2 || (*told)[1] != "PRJ-1/"+parent.ID {
		t.Errorf("told = %v, want the subticket then its parent", *told)
	}
	got, _ := ts.Get("PRJ-1", parent.ID)
	if got.Status != TicketReady || got.Progress == nil || got.Progress.Total != 2 {
		t.Errorf("parent = %+v, want ready with progress over 2", got)
	}
	if bv, _ := ts.Get("PRJ-1", b.ID); bv.Runnable {
		t.Error("b waits for a, which is not done, so b is not runnable")
	}

	ts.Update("PRJ-1", a.ID, TicketPatch{Status: ptr(TicketDone)})
	ts.Update("PRJ-1", b.ID, TicketPatch{Status: ptr(TicketReady)})
	if bv, _ := ts.Get("PRJ-1", b.ID); !bv.Runnable {
		t.Error("b is ready and a is done, so b is runnable")
	}
	ts.Update("PRJ-1", b.ID, TicketPatch{Status: ptr(TicketClosed)})
	if p, _ := ts.Get("PRJ-1", parent.ID); p.Status != TicketBlocked {
		t.Errorf("parent = %s, want blocked (one done, one closed: a part was left undone)", p.Status)
	}
	if a.By != "run RUN-7" {
		t.Errorf("a.By = %q, want the agent that made it", a.By)
	}
}

func TestDeleteRefusalsAndComments(t *testing.T) {
	ts, _ := newTestTickets(t, "")
	parent := mustCreate(t, ts, NewTicket{Title: "goal"})
	kidv := mustCreate(t, ts, NewTicket{Title: "kid", Parent: parent.ID})
	waiter := mustCreate(t, ts, NewTicket{Title: "waiter", DependsOn: []string{kidv.ID}})

	refusal(t, ts.Delete("PRJ-1", parent.ID), "has subtickets")
	refusal(t, ts.Delete("PRJ-1", kidv.ID), "waits for")
	if err := ts.Delete("PRJ-1", "TCK-99"); !errors.Is(err, ErrNoTicket) {
		t.Errorf("unknown = %v, want ErrNoTicket", err)
	}

	_, err := ts.Comment("PRJ-1", waiter.ID, "you", "  ")
	refusal(t, err, "empty")
	v, err := ts.Comment("PRJ-1", waiter.ID, "run RUN-3", "looks done")
	if err != nil || len(v.Comments) != 1 || v.Comments[0].By != "run RUN-3" {
		t.Errorf("comment = %+v, %v", v.Comments, err)
	}
	_, err = ts.Create("PRJ-1", NewTicket{Title: "   "})
	refusal(t, err, "needs a title")
	_, err = ts.Update("PRJ-1", waiter.ID, TicketPatch{Status: ptr("doing")})
	refusal(t, err, "unknown status")
}

func TestAWriteThatFailsChangesNothing(t *testing.T) {
	dir := t.TempDir()
	ts, told := newTestTickets(t, dir)
	one := mustCreate(t, ts, NewTicket{Title: "one"})
	projectDir := filepath.Join(dir, "projects", "PRJ-1")
	if err := os.Chmod(projectDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(projectDir, 0o700) })
	*told = nil

	if _, err := ts.Update("PRJ-1", one.ID, TicketPatch{Status: ptr(TicketReady)}); err == nil {
		t.Fatal("a failed write reported success")
	}
	if v, _ := ts.Get("PRJ-1", one.ID); v.Status != TicketOpen {
		t.Errorf("status = %s, want open after a failed write", v.Status)
	}
	if len(*told) != 0 {
		t.Errorf("told = %v, want nothing announced", *told)
	}
}

func TestParallelWritesKeepEveryTicket(t *testing.T) {
	ts, _ := newTestTickets(t, t.TempDir())
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ts.Create("PRJ-1", NewTicket{Title: "t"})
		}()
	}
	wg.Wait()
	if list, _ := ts.List("PRJ-1"); len(list) != 20 {
		t.Errorf("tickets = %d, want 20", len(list))
	}
}

func TestANewSubticketCannotCloseACycleThroughItsParent(t *testing.T) {
	ts, _ := newTestTickets(t, "")
	parent := mustCreate(t, ts, NewTicket{Title: "goal"})
	x := mustCreate(t, ts, NewTicket{Title: "x", DependsOn: []string{parent.ID}})
	_, err := ts.Create("PRJ-1", NewTicket{Title: "kid", Parent: parent.ID, DependsOn: []string{x.ID}})
	refusal(t, err, "that makes a cycle")
}

func TestAPatchThatChangesNothingIsNotSavedOrAnnounced(t *testing.T) {
	ts, told := newTestTickets(t, "")
	a := mustCreate(t, ts, NewTicket{Title: "a"})
	b := mustCreate(t, ts, NewTicket{Title: "b", DependsOn: []string{a.ID}})
	ts.now = func() time.Time { return b.Updated.Add(time.Hour) }
	*told = nil
	for _, p := range []TicketPatch{{}, {Status: ptr(TicketOpen)}, {DependsOn: &[]string{a.ID}}} {
		got, err := ts.Update("PRJ-1", b.ID, p)
		if err != nil || !got.Updated.Equal(b.Updated) {
			t.Errorf("Update(%+v) = %v, %v, want no change", p, got.Updated, err)
		}
	}
	if len(*told) != 0 {
		t.Errorf("told = %v, want nothing", *told)
	}
	if got, _ := ts.Update("PRJ-1", b.ID, TicketPatch{DependsOn: &[]string{}}); !got.Updated.After(b.Updated) {
		t.Error("removing a dependency is a change and must bump Updated")
	}
}

func TestARunStartsAndFinishesATicket(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts, _ := newTestTickets(t, t.TempDir())
	a := mustCreate(t, ts, NewTicket{Title: "a"})
	_, err := ts.Start("PRJ-1", a.ID, "RUN-1")
	refusal(t, err, "TCK-1 is not runnable")
	if _, err := ts.Update("PRJ-1", a.ID, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		t.Fatal(err)
	}

	v, err := ts.Start("PRJ-1", a.ID, "RUN-1")
	if err != nil || v.Status != TicketRunning || !slices.Equal(v.Runs, []string{"RUN-1"}) {
		t.Fatalf("start = %+v, %v", v, err)
	}
	_, err = ts.Start("PRJ-1", a.ID, "RUN-2")
	refusal(t, err, "TCK-1 is already running")

	v, err = ts.Finish("PRJ-1", a.ID, "RUN-1", TicketBlocked, "the main checkout has uncommitted changes", true, "")
	if err != nil || v.Status != TicketBlocked || !v.MergePending || len(v.Comments) != 1 ||
		v.Comments[0].By != "aigem" {
		t.Fatalf("blocked = %+v, %v", v, err)
	}
	v, err = ts.Start("PRJ-1", a.ID, "RUN-1")
	if err != nil || v.Status != TicketRunning || v.MergePending || len(v.Runs) != 1 {
		t.Fatalf("a second turn = %+v, %v, want running again with the same run", v, err)
	}
	v, err = ts.Finish("PRJ-1", a.ID, "RUN-1", TicketDone, "Merged.", true, "")
	if err != nil || v.Status != TicketDone || v.MergePending {
		t.Fatalf("done = %+v, %v", v, err)
	}
	_, err = ts.Finish("PRJ-1", a.ID, "RUN-1", TicketBlocked, "late", false, "")
	refusal(t, err, "TCK-1 is done; no run drives it")
	_, err = ts.Finish("PRJ-1", a.ID, "RUN-1", TicketOpen, "x", false, "")
	refusal(t, err, "cannot leave a ticket open")
}

func TestARunningSubticketDrivesItsParentAndAParentCannotRun(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts, told := newTestTickets(t, t.TempDir())
	parent := mustCreate(t, ts, NewTicket{Title: "goal"})
	kid := mustCreate(t, ts, NewTicket{Title: "kid", Parent: parent.ID})
	if _, err := ts.Update("PRJ-1", kid.ID, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		t.Fatal(err)
	}
	_, err := ts.Start("PRJ-1", parent.ID, "RUN-1")
	refusal(t, err, "TCK-1 is not runnable")
	*told = nil
	if _, err := ts.Start("PRJ-1", kid.ID, "RUN-1"); err != nil {
		t.Fatal(err)
	}
	if p, _ := ts.Get("PRJ-1", parent.ID); p.Status != TicketRunning {
		t.Errorf("parent = %s, want running", p.Status)
	}
	if !slices.Equal(*told, []string{"PRJ-1/TCK-2", "PRJ-1/TCK-1"}) {
		t.Errorf("announced = %v, want the subticket then its parent", *told)
	}
}

func TestALongRunCommentIsCut(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts, _ := newTestTickets(t, t.TempDir())
	a := mustCreate(t, ts, NewTicket{Title: "a"})
	if _, err := ts.Update("PRJ-1", a.ID, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Start("PRJ-1", a.ID, "RUN-1"); err != nil {
		t.Fatal(err)
	}
	v, err := ts.Finish("PRJ-1", a.ID, "RUN-1", TicketBlocked, strings.Repeat("é", 20<<10), false, "")
	if err != nil {
		t.Fatal(err)
	}
	if c := v.Comments[0].Text; len(c) > 16<<10+len("…") || !strings.HasSuffix(c, "…") {
		t.Errorf("comment is %d bytes, want at most 16 KiB and a mark that it was cut", len(c))
	}
}

func TestOnlyTheLastRunStartsOrFinishesATicket(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts, _ := newTestTickets(t, t.TempDir())
	a := mustCreate(t, ts, NewTicket{Title: "a"})
	ready := TicketPatch{Status: ptr(TicketReady)}
	if _, err := ts.Update("PRJ-1", a.ID, ready); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Start("PRJ-1", a.ID, "RUN-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Finish("PRJ-1", a.ID, "RUN-1", TicketBlocked, "stuck", false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Update("PRJ-1", a.ID, ready); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Start("PRJ-1", a.ID, "RUN-2"); err != nil {
		t.Fatal(err)
	}

	_, err := ts.Finish("PRJ-1", a.ID, "RUN-1", TicketDone, "late", false, "")
	refusal(t, err, "TCK-1 is driven by another run")
	_, err = ts.Start("PRJ-1", a.ID, "RUN-1")
	refusal(t, err, "TCK-1 is driven by another run")
	if _, err := ts.Finish("PRJ-1", a.ID, "RUN-2", TicketBlocked, "stuck", false, ""); err != nil {
		t.Fatal(err)
	}
	_, err = ts.Start("PRJ-1", a.ID, "RUN-1")
	refusal(t, err, "TCK-1 is driven by another run")
	v, err := ts.Start("PRJ-1", a.ID, "RUN-2")
	if err != nil || v.Status != TicketRunning {
		t.Fatalf("last run take back = %+v, %v", v, err)
	}
}

func TestAPlanStartsOnlyOnAnOpenTopLevelTicketAndEndsInReview(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts, _ := newTestTickets(t, t.TempDir())
	goal := mustCreate(t, ts, NewTicket{Title: "goal"})
	split := mustCreate(t, ts, NewTicket{Title: "split"})
	kid := mustCreate(t, ts, NewTicket{Title: "kid", Parent: split.ID})
	ready := mustCreate(t, ts, NewTicket{Title: "ready"})
	if _, err := ts.Update("PRJ-1", ready.ID, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		t.Fatal(err)
	}

	_, err := ts.StartPlan("PRJ-1", kid.ID, "RUN-1")
	refusal(t, err, "TCK-3 is a subticket; only a top-level ticket is planned")
	_, err = ts.StartPlan("PRJ-1", split.ID, "RUN-1")
	refusal(t, err, "TCK-2 already has subtickets")
	_, err = ts.StartPlan("PRJ-1", ready.ID, "RUN-1")
	refusal(t, err, "TCK-4 is ready, not open")

	v, err := ts.StartPlan("PRJ-1", goal.ID, "RUN-1")
	if err != nil || v.Status != TicketPlanning || !slices.Equal(v.Runs, []string{"RUN-1"}) {
		t.Fatalf("plan = %+v, %v", v, err)
	}
	_, err = ts.StartPlan("PRJ-1", goal.ID, "RUN-2")
	refusal(t, err, "TCK-1 is planning, not open")
	_, err = ts.PlanReview("PRJ-1", goal.ID, "RUN-2", "x")
	refusal(t, err, "TCK-1 is driven by another run")

	if _, err := ts.create("PRJ-1", NewTicket{Title: "draft", Parent: goal.ID}, "RUN-1"); err != nil {
		t.Fatal(err)
	}
	v, err = ts.PlanReview("PRJ-1", goal.ID, "RUN-1", "Three steps.")
	if err != nil || v.Status != TicketReview || lastComment(v) != "Three steps." || v.Comments[0].By != "aigem" {
		t.Fatalf("review = %+v, %v", v, err)
	}
	refusal(t, ts.Delete("PRJ-1", goal.ID), "TCK-1 is review; it cannot be deleted now")
	v, err = ts.StartPlan("PRJ-1", goal.ID, "RUN-1")
	if err != nil || v.Status != TicketPlanning || len(v.Runs) != 1 {
		t.Fatalf("a person's turn in the planner = %+v, %v, want planning again with the same run", v, err)
	}
	_, err = ts.PlanReview("PRJ-1", ready.ID, "RUN-1", "x")
	refusal(t, err, "TCK-4 is driven by another run")
}

func TestADraftIsHeldWhileItsParentIsPlannedOrReviewed(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts, _ := newTestTickets(t, t.TempDir())
	goal := mustCreate(t, ts, NewTicket{Title: "goal"})
	other := mustCreate(t, ts, NewTicket{Title: "other"})
	if _, err := ts.StartPlan("PRJ-1", goal.ID, "RUN-1"); err != nil {
		t.Fatal(err)
	}
	a, err := ts.create("PRJ-1", NewTicket{Title: "a", Parent: goal.ID, By: "run RUN-1"}, "RUN-1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ts.create("PRJ-1", NewTicket{Title: "b", Parent: goal.ID, DependsOn: []string{a.ID}}, "RUN-1")
	if err != nil {
		t.Fatal(err)
	}
	if g, _ := ts.Get("PRJ-1", goal.ID); g.Status != TicketPlanning || g.Progress == nil || g.Progress.Total != 2 {
		t.Fatalf("parent = %s %+v, want planning with two subtickets", g.Status, g.Progress)
	}

	_, err = ts.Create("PRJ-1", NewTicket{Title: "mine", Parent: goal.ID})
	refusal(t, err, "TCK-1 is being planned")
	refusal(t, ts.Delete("PRJ-1", b.ID), "TCK-1 is being planned")
	_, err = ts.Update("PRJ-1", b.ID, TicketPatch{DependsOn: &[]string{}})
	refusal(t, err, "TCK-1 is being planned")
	_, err = ts.Update("PRJ-1", a.ID, TicketPatch{Status: ptr(TicketReady)})
	refusal(t, err, "TCK-3 is part of a plan in review")
	_, err = ts.Update("PRJ-1", other.ID, TicketPatch{DependsOn: &[]string{a.ID}})
	refusal(t, err, "TCK-3 is a draft of TCK-1's plan")
	_, err = ts.create("PRJ-1", NewTicket{Title: "x", Parent: other.ID}, "RUN-1")
	refusal(t, err, "RUN-1 does not plan TCK-2")
	_, err = ts.create("PRJ-1", NewTicket{Title: "x"}, "RUN-1")
	refusal(t, err, "RUN-1 only changes the subtickets of the ticket it plans")
	_, err = ts.create("PRJ-1", NewTicket{Title: "x", Parent: goal.ID}, "RUN-2")
	refusal(t, err, "RUN-2 does not plan TCK-1")
	if _, err := ts.update("PRJ-1", b.ID, TicketPatch{DependsOn: &[]string{}}, "RUN-1"); err != nil {
		t.Fatalf("the planner relinks = %v", err)
	}
	if err := ts.remove("PRJ-1", b.ID, "RUN-1"); err != nil {
		t.Fatalf("the planner deletes = %v", err)
	}

	if _, err := ts.PlanReview("PRJ-1", goal.ID, "RUN-1", "One step."); err != nil {
		t.Fatal(err)
	}
	_, err = ts.create("PRJ-1", NewTicket{Title: "late", Parent: goal.ID}, "RUN-1")
	refusal(t, err, "TCK-1 is review, not planning")
	mine, err := ts.Create("PRJ-1", NewTicket{Title: "mine", Parent: goal.ID, By: "you"})
	if err != nil {
		t.Fatalf("a person adds a subticket in review = %v", err)
	}
	if _, err := ts.Update("PRJ-1", mine.ID, TicketPatch{DependsOn: &[]string{a.ID}}); err != nil {
		t.Fatalf("a person relinks inside the plan = %v", err)
	}
	_, err = ts.Update("PRJ-1", mine.ID, TicketPatch{Status: ptr(TicketClosed)})
	refusal(t, err, mine.ID+" is part of a plan in review")
	if _, err := ts.Update("PRJ-1", mine.ID, TicketPatch{DependsOn: &[]string{}}); err != nil {
		t.Fatal(err)
	}
	if err := ts.Delete("PRJ-1", mine.ID); err != nil {
		t.Fatalf("a person deletes a draft in review = %v", err)
	}
	if g, _ := ts.Get("PRJ-1", goal.ID); g.Status != TicketReview {
		t.Errorf("parent = %s, want review: it is not derived while reviewed", g.Status)
	}
}

func TestAPersonApprovesARevisedPlan(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts, _ := newTestTickets(t, t.TempDir())
	goal := mustCreate(t, ts, NewTicket{Title: "goal"})
	_, err := ts.Approve("PRJ-1", goal.ID)
	refusal(t, err, "TCK-1 is open, not in review")
	if _, err := ts.StartPlan("PRJ-1", goal.ID, "RUN-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.PlanReview("PRJ-1", goal.ID, "RUN-1", "Nothing to split."); err != nil {
		t.Fatal(err)
	}
	_, err = ts.Approve("PRJ-1", goal.ID)
	refusal(t, err, "TCK-1's plan has no subtickets; revise or reject it")
	_, err = ts.Revise("PRJ-1", goal.ID, "RUN-1", "  ")
	refusal(t, err, "feedback cannot be empty")

	v, err := ts.Revise("PRJ-1", goal.ID, "RUN-1", "Split it in two.")
	if err != nil || v.Status != TicketPlanning || len(v.Runs) != 1 || lastComment(v) != "Split it in two." ||
		v.Comments[len(v.Comments)-1].By != "you" {
		t.Fatalf("revise = %+v, %v", v, err)
	}
	a, err := ts.create("PRJ-1", NewTicket{Title: "a", Parent: goal.ID}, "RUN-1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ts.create("PRJ-1", NewTicket{Title: "b", Parent: goal.ID, DependsOn: []string{a.ID}}, "RUN-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.PlanReview("PRJ-1", goal.ID, "RUN-1", "Two steps."); err != nil {
		t.Fatal(err)
	}
	v, err = ts.Approve("PRJ-1", goal.ID)
	if err != nil || v.ID != goal.ID || v.Status != TicketReady {
		t.Fatalf("approve = %s %s, %v, want the parent ready", v.ID, v.Status, err)
	}
	for _, id := range []string{a.ID, b.ID} {
		if k, _ := ts.Get("PRJ-1", id); k.Status != TicketReady {
			t.Errorf("%s = %s, want ready", id, k.Status)
		}
	}
	if k, _ := ts.Get("PRJ-1", a.ID); !k.Runnable {
		t.Error("the first step of an approved plan is not runnable")
	}
	_, err = ts.Reject("PRJ-1", goal.ID, "x")
	refusal(t, err, "TCK-1 is ready, not in review")
}

func TestARejectedPlanLosesItsDraftAndAReviseCanTakeANewRun(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts, _ := newTestTickets(t, t.TempDir())
	goal := mustCreate(t, ts, NewTicket{Title: "goal"})
	if _, err := ts.StartPlan("PRJ-1", goal.ID, "RUN-1"); err != nil {
		t.Fatal(err)
	}
	a, _ := ts.create("PRJ-1", NewTicket{Title: "a", Parent: goal.ID}, "RUN-1")
	if _, err := ts.create("PRJ-1", NewTicket{Title: "b", Parent: goal.ID, DependsOn: []string{a.ID}},
		"RUN-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.PlanReview("PRJ-1", goal.ID, "RUN-1", "Two steps."); err != nil {
		t.Fatal(err)
	}
	_, err := ts.Reject("PRJ-1", goal.ID, " ")
	refusal(t, err, "a rejection needs a reason")

	v, err := ts.Revise("PRJ-1", goal.ID, "RUN-4", "Try again.")
	if err != nil || !slices.Equal(v.Runs, []string{"RUN-1", "RUN-4"}) || v.Status != TicketPlanning {
		t.Fatalf("revise with a new run = %+v, %v", v, err)
	}
	if _, err := ts.PlanReview("PRJ-1", goal.ID, "RUN-4", "Same plan."); err != nil {
		t.Fatal(err)
	}
	v, err = ts.Reject("PRJ-1", goal.ID, "too big")
	if err != nil || v.Status != TicketOpen || v.Progress != nil || lastComment(v) != "Plan rejected: too big" {
		t.Fatalf("reject = %+v, %v", v, err)
	}
	if list, _ := ts.List("PRJ-1"); len(list) != 1 {
		t.Errorf("tickets after reject = %d, want only the parent", len(list))
	}
	if _, err := ts.StartPlan("PRJ-1", goal.ID, "RUN-5"); err != nil {
		t.Errorf("a rejected ticket cannot be planned again: %v", err)
	}
}

func TestBlockMovesOnlyARunnableReadyTicket(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ts, told := newTestTickets(t, t.TempDir())
	first := mustCreate(t, ts, NewTicket{Title: "first"})
	waits := mustCreate(t, ts, NewTicket{Title: "waits", DependsOn: []string{first.ID}})
	_, err := ts.Block("PRJ-1", first.ID, "x")
	refusal(t, err, "TCK-1 is open, not ready")
	for _, id := range []string{first.ID, waits.ID} {
		if _, err := ts.Update("PRJ-1", id, TicketPatch{Status: ptr(TicketReady)}); err != nil {
			t.Fatal(err)
		}
	}
	_, err = ts.Block("PRJ-1", waits.ID, "x")
	refusal(t, err, "TCK-2 is not runnable")

	n := len(*told)
	v, err := ts.Block("PRJ-1", first.ID, "the dispatcher could not start it: boom")
	if err != nil || v.Status != TicketBlocked || len(v.Comments) != 1 ||
		v.Comments[0].By != "aigem" || v.Comments[0].Text != "the dispatcher could not start it: boom" {
		t.Fatalf("Block = %+v, %v", v, err)
	}
	if len(*told) != n+1 {
		t.Errorf("announced %v, want the blocked ticket once more", *told)
	}
	_, err = ts.Block("PRJ-1", first.ID, "again")
	refusal(t, err, "TCK-1 is blocked, not ready")
	if _, err := ts.Block("PRJ-1", "TCK-9", "x"); !errors.Is(err, ErrNoTicket) {
		t.Errorf("unknown ticket = %v, want ErrNoTicket", err)
	}
}

func TestAutomationSettingsSurviveARestartAndNormalize(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	ts, _ := newTestTickets(t, dir)
	plan := mustCreate(t, ts, NewTicket{Title: "plan", By: "you", AutoPlan: true, AutoApprove: true})
	if !plan.AutoPlan || !plan.AutoApprove {
		t.Fatalf("created = %+v, want both automation settings on", plan)
	}
	// Auto-approve without auto-plan has nothing to approve, so it is normalized off.
	plain := mustCreate(t, ts, NewTicket{Title: "plain", By: "you", AutoApprove: true})
	if plain.AutoPlan || plain.AutoApprove {
		t.Errorf("plain = %+v, want both off (auto-approve needs auto-plan)", plain)
	}
	// A subticket never automates.
	parent := mustCreate(t, ts, NewTicket{Title: "goal", By: "you", AutoPlan: true})
	kid := mustCreate(t, ts, NewTicket{Title: "kid", Parent: parent.ID, AutoPlan: true, AutoApprove: true})
	if kid.AutoPlan || kid.AutoApprove {
		t.Errorf("subticket = %+v, want both automation settings off", kid)
	}

	again, _ := newTestTickets(t, dir)
	for _, tk := range []TicketView{plan, plain, parent, kid} {
		v, err := again.Get("PRJ-1", tk.ID)
		if err != nil {
			t.Fatal(err)
		}
		if v.AutoPlan != tk.AutoPlan || v.AutoApprove != tk.AutoApprove {
			t.Errorf("%s after restart = plan %v approve %v, want plan %v approve %v",
				tk.ID, v.AutoPlan, v.AutoApprove, tk.AutoPlan, tk.AutoApprove)
		}
	}
}

func TestAnOldRecordWithoutAutomationSettingsReadsBackOff(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "projects", "PRJ-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := `{"next":2,"tickets":[{"id":"TCK-1","repo":"","title":"old","body":"","status":"open",` +
		`"by":"you","created":"2026-10-09T12:00:00Z","updated":"2026-10-09T12:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(dir, "projects", "PRJ-1", "tickets.json"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	ts, _ := newTestTickets(t, dir)
	v, err := ts.Get("PRJ-1", "TCK-1")
	if err != nil {
		t.Fatal(err)
	}
	if v.AutoPlan || v.AutoApprove {
		t.Errorf("old record = plan %v approve %v, want both off", v.AutoPlan, v.AutoApprove)
	}
}

func TestPatchAutoApproveTurnsItOnAndOff(t *testing.T) {
	ts, told := newTestTickets(t, "")
	plan := mustCreate(t, ts, NewTicket{Title: "plan", AutoPlan: true})
	plain := mustCreate(t, ts, NewTicket{Title: "plain"})

	// Absent leaves the mark as it is and announces nothing.
	n := len(*told)
	if _, err := ts.Update("PRJ-1", plan.ID, TicketPatch{}); err != nil {
		t.Fatal(err)
	}
	if len(*told) != n {
		t.Errorf("announced %v, want nothing for an empty patch", *told)
	}
	// Turning it on needs auto-plan.
	_, err := ts.Update("PRJ-1", plain.ID, TicketPatch{AutoApprove: ptr(true)})
	refusal(t, err, "auto-approve needs auto-plan")
	// On, then off again; both are announced like any other change.
	v, err := ts.Update("PRJ-1", plan.ID, TicketPatch{AutoApprove: ptr(true)})
	if err != nil || !v.AutoApprove {
		t.Fatalf("approve on = %+v, %v", v, err)
	}
	if len(*told) != n+1 || (*told)[n] != "PRJ-1/"+plan.ID {
		t.Errorf("announced %v, want the ticket once", *told)
	}
	v, err = ts.Update("PRJ-1", plan.ID, TicketPatch{AutoApprove: ptr(false)})
	if err != nil || v.AutoApprove {
		t.Fatalf("approve off = %+v, %v", v, err)
	}
	// A subticket never carries the mark.
	parent := mustCreate(t, ts, NewTicket{Title: "goal", AutoPlan: true})
	kid := mustCreate(t, ts, NewTicket{Title: "kid", Parent: parent.ID})
	_, err = ts.Update("PRJ-1", kid.ID, TicketPatch{AutoApprove: ptr(true)})
	refusal(t, err, "auto-approve needs auto-plan")
}
