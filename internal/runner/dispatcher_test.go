package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func (f *fixture) setDispatch(slots int, paused bool) {
	f.t.Helper()
	if _, err := f.projects.SetDispatch(f.project, &slots, &paused, nil); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) dispatcherConfig() DispatcherConfig {
	return DispatcherConfig{
		Projects: f.projects, Tickets: f.tickets, TicketRuns: f.tr,
		Started: func(_ string, v TicketView, run string) { f.tell("started: " + v.ID + " " + run) },
	}
}

func (f *fixture) dispatcher() *Dispatcher { return newDispatcher(f.dispatcherConfig()) }

func (f *fixture) pass(d *Dispatcher) {
	f.t.Helper()
	if !d.pass() {
		f.t.Fatal("the dispatcher stopped")
	}
}

func (f *fixture) tell(s string) {
	f.mu.Lock()
	f.told = append(f.told, s)
	f.mu.Unlock()
}

func (f *fixture) said() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.told)
}

func (f *fixture) count(prefix string) int {
	n := 0
	for _, s := range f.said() {
		if strings.HasPrefix(s, prefix) {
			n++
		}
	}
	return n
}

func (f *fixture) ticket(id string) TicketView {
	f.t.Helper()
	v, err := f.tickets.Get(f.project, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

func TestTheDispatcherFillsFreeSlotsOldestFirst(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	first := f.ready("first")
	waits, err := f.tickets.Create(f.project, NewTicket{Title: "waits", DependsOn: []string{first}})
	if err != nil {
		t.Fatal(err)
	}
	goal := f.openTicket("goal")
	step, err := f.tickets.Create(f.project, NewTicket{Title: "step", Parent: goal})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{waits.ID, step.ID} {
		if _, err := f.tickets.Update(f.project, id, TicketPatch{Status: ptr(TicketReady)}); err != nil {
			t.Fatal(err)
		}
	}
	stuck := f.ready("stuck")
	planMe := f.openTicket("plan me")
	mine := f.ready("mine")
	last := f.ready("last")

	f.script.then(say("Which one?"))
	f.start(stuck)
	f.next(stuck, 0)
	f.script.then(hold(), hold(), hold(), hold(), hold())
	f.plan(planMe)
	f.start(mine)

	// planMe's plan and mine's run hold two slots, so four leave room for first and step.
	f.setDispatch(4, false)
	d := f.dispatcher()
	f.pass(d)
	for id, want := range map[string]string{
		first: TicketRunning, step.ID: TicketRunning, waits.ID: TicketReady, last: TicketReady,
		stuck: TicketBlocked, planMe: TicketPlanning, mine: TicketRunning, goal: TicketRunning,
	} {
		if got := f.ticket(id).Status; got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}

	f.setDispatch(5, false)
	f.pass(d)
	if s := f.ticket(last).Status; s != TicketRunning {
		t.Fatalf("with a fifth slot last is %s, want running", s)
	}
	for _, id := range []string{first, step.ID, last} {
		if f.count("started: "+id+" "+runIDPrefix) != 1 {
			t.Errorf("Started was not told about %s once: %v", id, f.said())
		}
	}
	if f.count("started: ") != 3 {
		t.Errorf("told %v, want only the dispatcher's three starts", f.said())
	}
}

func TestPauseStopsNewStartsAndResumeFillsTheSlots(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	one, two := f.ready("one"), f.ready("two")
	f.script.then(hold(), hold())
	d := f.dispatcher()
	after := func(slots int, paused bool, a, b string) {
		t.Helper()
		f.setDispatch(slots, paused)
		f.pass(d)
		if x, y := f.ticket(one).Status, f.ticket(two).Status; x != a || y != b {
			t.Fatalf("slots %d, paused %v: one %s, two %s; want %s and %s", slots, paused, x, y, a, b)
		}
	}
	after(1, true, TicketReady, TicketReady)
	after(1, false, TicketRunning, TicketReady)
	after(2, true, TicketRunning, TicketReady)
	after(0, false, TicketRunning, TicketReady)
	after(2, false, TicketRunning, TicketRunning)
}

func TestAFinishedTicketFreesItsSlotForTheNext(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	d := newDispatcher(f.dispatcherConfig())
	f.tickets.notify = func(string, TicketView) { d.Wake() }
	first, second := f.ready("first"), f.ready("second")
	wrote := edit(filepath.Join(f.worktree(first), "a.txt"), "a\n", done("Did first."))
	f.script.then(wrote, say("ok"), hold())
	f.setDispatch(1, false)
	go d.loop()
	t.Cleanup(d.Close)

	waitUntil(t, func() bool { return f.toldAbout("started: " + second) })
	if a, b := f.ticket(first).Status, f.ticket(second).Status; a != TicketDone || b != TicketRunning {
		t.Fatalf("first is %s, second %s; want done and running", a, b)
	}
	if !f.toldAbout("started: " + first) {
		t.Errorf("told %v", f.said())
	}

	d.Close()
	late := f.ready("late")
	f.setDispatch(2, false)
	d.Wake()
	if s := f.ticket(late).Status; s != TicketReady {
		t.Errorf("after Close the ticket is %s, want ready", s)
	}
	d.Close()
}

func TestWakeUpsCoalesce(t *testing.T) {
	d := newDispatcher(DispatcherConfig{})
	for range 3 {
		d.Wake()
	}
	if n := len(d.wake); n != 1 {
		t.Errorf("%d wake-ups pending, want 1", n)
	}
}

func TestTheDispatcherStopsWhenTheRunsClose(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("never")
	f.tr.Close()
	f.setDispatch(1, false)
	if f.dispatcher().pass() {
		t.Fatal("the dispatcher went on after the ticket runs closed")
	}
	if v := f.ticket(id); v.Status != TicketReady || len(v.Comments) != 0 {
		t.Errorf("ticket = %s with %d comments, want ready and untouched", v.Status, len(v.Comments))
	}
}

func TestADispatcherBlocksABrokenTicketOnceAndGoesOn(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	broken := f.ready("in the way")
	writeFile(t, f.worktree(broken), "left.txt", "x")
	next := f.ready("next")
	f.script.then(hold())
	f.setDispatch(1, false)
	d := f.dispatcher()
	f.pass(d)

	if s := f.ticket(next).Status; s != TicketRunning {
		t.Fatalf("next is %s, want running in the same pass", s)
	}
	want := "the dispatcher could not start it: " + f.worktree(broken) +
		" is in the way of the worktree for " + broken + "; remove it"
	v := f.ticket(broken)
	if v.Status != TicketBlocked || len(v.Comments) != 1 || v.Comments[0].By != "aigem" ||
		v.Comments[0].Text != want {
		t.Fatalf("broken = %s %+v", v.Status, v.Comments)
	}
	f.pass(d)
	if n := len(f.ticket(broken).Comments); n != 1 {
		t.Errorf("the broken ticket has %d comments, want it tried once", n)
	}
	if n := f.count("blocked: the dispatcher could not start it: "); n != 1 {
		t.Errorf("finished told %d times, want once: %v", n, f.said())
	}
}

func TestTheDispatcherHoldsWhileTheDaemonIsFull(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	var chats []RunView
	for range maxLiveRuns {
		v, err := f.runs.Create(context.Background(), RunRequest{})
		if err != nil {
			t.Fatal(err)
		}
		chats = append(chats, v)
	}
	id := f.ready("waits for room")
	f.script.then(hold())
	f.setDispatch(1, false)
	d := f.dispatcher()
	f.pass(d)
	v := f.ticket(id)
	if v.Status != TicketReady || len(v.Comments) != 0 || pathExists(f.worktree(id)) || !d.held {
		t.Fatalf("while full = %s %+v, held %v; want ready, untouched, no worktree, held",
			v.Status, v.Comments, d.held)
	}
	if err := f.runs.Remove(chats[0].ID); err != nil {
		t.Fatal(err)
	}
	f.pass(d)
	if s := f.ticket(id).Status; s != TicketReady {
		t.Fatalf("a wake while held started it: %s", s)
	}
	d.held = false
	f.pass(d)
	if s := f.ticket(id).Status; s != TicketRunning {
		t.Fatalf("after the tick the ticket is %s, want running", s)
	}
}

func TestAFailureNotOfTheTicketHoldsUntilTheTick(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	one, two := f.ready("one"), f.ready("two")
	writeFile(t, f.repo, ".aigem", "not a directory")
	f.setDispatch(2, false)
	d := f.dispatcher()
	f.pass(d)
	for _, id := range []string{one, two} {
		if v := f.ticket(id); v.Status != TicketReady || len(v.Comments) != 0 {
			t.Fatalf("%s = %s %+v, want ready and untouched", id, v.Status, v.Comments)
		}
	}
	if !d.held || f.count("blocked: ") != 0 {
		t.Fatalf("held %v, told %v; want held and nothing blocked", d.held, f.said())
	}
	if err := os.Remove(filepath.Join(f.repo, ".aigem")); err != nil {
		t.Fatal(err)
	}
	f.script.then(hold(), hold())
	f.pass(d)
	if s := f.ticket(one).Status; s != TicketReady {
		t.Fatalf("a wake while held started one: %s", s)
	}
	d.held = false
	f.pass(d)
	for _, id := range []string{one, two} {
		if s := f.ticket(id).Status; s != TicketRunning {
			t.Errorf("after the tick %s is %s, want running", id, s)
		}
	}
}

func TestAFailingProjectDoesNotHoldTheOthers(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	f.script.then(hold())
	broken := f.ready("broken")
	writeFile(t, f.repo, ".aigem", "not a directory")
	other, err := f.projects.Add(gitRepo(t, "main"), "")
	if err != nil {
		t.Fatal(err)
	}
	v, err := f.tickets.Create(other.ID, NewTicket{Title: "fine", Body: "Do fine."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.Update(other.ID, v.ID, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		t.Fatal(err)
	}
	f.setDispatch(1, false)
	one := 1
	if _, err := f.projects.SetDispatch(other.ID, &one, new(bool), nil); err != nil {
		t.Fatal(err)
	}
	d := f.dispatcher()
	f.pass(d)
	if s := f.ticket(broken).Status; s != TicketReady {
		t.Errorf("the failing project's ticket is %s, want ready", s)
	}
	got, err := f.tickets.Get(other.ID, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != TicketRunning || !d.held {
		t.Fatalf("other ticket %s, held %v; want running and held", got.Status, d.held)
	}
}

func TestADispatcherLeavesATicketAPersonIsStarting(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("mine")
	key := f.project + "/" + id
	f.tr.mu.Lock()
	f.tr.starting[key] = true
	f.tr.mu.Unlock()
	f.script.then(hold())
	f.setDispatch(1, false)
	d := f.dispatcher()
	f.pass(d)
	if v := f.ticket(id); v.Status != TicketReady || len(v.Comments) != 0 || d.held {
		t.Fatalf("while a person starts it = %s %+v, held %v; want ready, untouched, not held",
			v.Status, v.Comments, d.held)
	}
	f.tr.mu.Lock()
	delete(f.tr.starting, key)
	f.tr.mu.Unlock()
	f.pass(d)
	if s := f.ticket(id).Status; s != TicketRunning {
		t.Fatalf("the ticket is %s, want running", s)
	}
}

func TestADispatcherIgnoresATicketDeletedUnderIt(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	listed := NewTickets(TicketsConfig{Dir: t.TempDir()})
	v, err := listed.Create(f.project, NewTicket{Title: "gone"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := listed.Update(f.project, v.ID, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		t.Fatal(err)
	}
	f.setDispatch(1, false)
	cfg := f.dispatcherConfig()
	cfg.Tickets = listed
	d := newDispatcher(cfg)
	f.pass(d)
	if got, _ := listed.Get(f.project, v.ID); got.Status != TicketReady || len(got.Comments) != 0 || d.held {
		t.Fatalf("ticket = %s %+v, held %v; want ready, untouched, not held", got.Status, got.Comments, d.held)
	}
}

// autoOpen makes an open top-level ticket that auto-plans.
func (f *fixture) autoOpen(title string) string {
	f.t.Helper()
	v, err := f.tickets.Create(f.project, NewTicket{Title: title, Body: "Plan " + title + ".", AutoPlan: true})
	if err != nil {
		f.t.Fatal(err)
	}
	return v.ID
}

// autoPlan drives one auto-plan ticket to review through the real planner: the scripted model
// plans one subticket, and the ticket lands in review, freeing its slot.
func (f *fixture) autoPlan(id string) {
	f.t.Helper()
	f.script.then(call("create_subticket", `{"title":"Schema",`+sections+`}`),
		call("plan_done", `{"summary":"One step."}`), say("ok"))
	v := f.plan(id)
	f.next(id, 0)
	f.idle(v.ID)
	if s := f.ticket(id).Status; s != TicketReview {
		f.t.Fatalf("%s is %s after planning, want review", id, s)
	}
}

// autoPlanOpened drives an auto-plan ticket whose planner run the dispatcher already opened:
// it scripts the plan to land in review, freeing the slot.
func (f *fixture) autoPlanOpened(id string) {
	f.t.Helper()
	f.script.then(call("create_subticket", `{"title":"Schema",`+sections+`}`),
		call("plan_done", `{"summary":"One step."}`), say("ok"))
	tk := f.ticket(id)
	if len(tk.Runs) == 0 {
		f.t.Fatalf("%s has no run, want the dispatcher to have opened one", id)
	}
	f.idle(tk.Runs[len(tk.Runs)-1])
	f.next(id, 0)
	if s := f.ticket(id).Status; s != TicketReview {
		f.t.Fatalf("%s is %s after planning, want review", id, s)
	}
}

func TestTheDispatcherPlansAutoTicketsWhenASlotFrees(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	one, two := f.autoOpen("one"), f.autoOpen("two")
	f.setDispatch(1, false)
	d := f.dispatcher()

	f.pass(d)
	if s := f.ticket(one).Status; s != TicketPlanning {
		t.Fatalf("one is %s, want planning", s)
	}
	if s := f.ticket(two).Status; s != TicketOpen {
		t.Fatalf("two is %s, want open while the slot is taken", s)
	}
	if f.count("started: "+one+" "+runIDPrefix) != 1 {
		t.Errorf("told %v, want one start of one", f.said())
	}

	// The plan reaches review, freeing the slot; the next pass starts exactly one more plan.
	f.autoPlanOpened(one)
	f.pass(d)
	if s := f.ticket(one).Status; s != TicketReview {
		t.Errorf("one is %s, want review", s)
	}
	if s := f.ticket(two).Status; s != TicketPlanning {
		t.Fatalf("two is %s, want planning", s)
	}
	if f.count("started: "+two+" "+runIDPrefix) != 1 {
		t.Errorf("told %v, want one start of two", f.said())
	}

	// A later pass must not plan the ticket a second time.
	f.pass(d)
	if n := len(f.ticket(two).Runs); n != 1 {
		t.Errorf("two has runs %v, want one", f.ticket(two).Runs)
	}
	if f.count("started: ") != 2 {
		t.Errorf("told %v, want only the two starts", f.said())
	}
}

func TestTheDispatcherLeavesAutoTicketsAlone(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	// A top-level ticket with a subticket is not planned again.
	goal := f.autoOpen("goal")
	kid, err := f.tickets.Create(f.project, NewTicket{Title: "kid", Parent: goal, AutoPlan: true})
	if err != nil {
		t.Fatal(err)
	}
	// A subticket never auto-plans, even with the flag on.
	other := f.openTicket("other")
	sub, err := f.tickets.Create(f.project, NewTicket{Title: "sub", Parent: other, AutoPlan: true})
	if err != nil {
		t.Fatal(err)
	}
	// A ticket without the flag waits for a person.
	plain := f.openTicket("plain")
	// A rejected plan keeps its run history and is not planned again.
	rejected := f.autoOpen("rejected")
	f.autoPlan(rejected)
	if _, err := f.tr.Reject(f.project, rejected, "too big"); err != nil {
		f.t.Fatal(err)
	}
	// The one open auto-plan ticket without a plan takes the slot.
	waiting := f.autoOpen("waiting")
	f.setDispatch(1, false)
	d := f.dispatcher()
	f.pass(d)
	if s := f.ticket(waiting).Status; s != TicketPlanning {
		t.Fatalf("waiting is %s, want planning", s)
	}
	for id, want := range map[string]string{
		goal: TicketOpen, kid.ID: TicketOpen, sub.ID: TicketOpen,
		plain: TicketOpen, rejected: TicketOpen,
	} {
		if got := f.ticket(id).Status; got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
	if f.count("started: ") != 1 {
		t.Errorf("told %v, want only the waiting's start", f.said())
	}
}

func TestPauseKeepsAutoTicketsWaiting(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.autoOpen("paused")
	f.setDispatch(1, true)
	d := f.dispatcher()
	f.pass(d)
	if s := f.ticket(id).Status; s != TicketOpen {
		t.Fatalf("while paused the ticket is %s, want open", s)
	}
	f.setDispatch(1, false)
	f.pass(d)
	if s := f.ticket(id).Status; s != TicketPlanning {
		t.Fatalf("after resume the ticket is %s, want planning", s)
	}
}

func TestAPlanHoldsASlotAgainstExecutions(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	// A ticket already planning holds the slot; a ready ticket waits for it.
	planning := f.autoOpen("planning")
	f.script.then(hold())
	f.setDispatch(1, false)
	d := f.dispatcher()
	f.pass(d)
	if s := f.ticket(planning).Status; s != TicketPlanning {
		t.Fatalf("planning is %s, want planning", s)
	}
	ready := f.ready("ready")
	f.pass(d)
	if s := f.ticket(ready).Status; s != TicketReady {
		t.Fatalf("ready is %s, want ready while the plan holds the slot", s)
	}
}

func TestTheDispatcherPlansAutoTicketsInCreationOrder(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	first, second := f.autoOpen("first"), f.autoOpen("second")
	f.script.then(hold(), hold())
	f.setDispatch(2, false)
	d := f.dispatcher()
	f.pass(d)
	for id, want := range map[string]string{first: TicketPlanning, second: TicketPlanning} {
		if got := f.ticket(id).Status; got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
	if said := f.said(); len(said) != 2 || !strings.HasPrefix(said[0], "started: "+first+" ") ||
		!strings.HasPrefix(said[1], "started: "+second+" ") {
		t.Errorf("told %v, want the two plans in creation order", said)
	}
}

func TestAStoppedDispatcherNeverPlansAnAutoTicket(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.autoOpen("cancelled")
	f.setDispatch(1, false)
	d := f.dispatcher()
	d.cancel()
	if d.pass() {
		t.Fatal("a pass after Close went on")
	}
	if v := f.ticket(id); v.Status != TicketOpen || len(v.Comments) != 0 {
		t.Errorf("ticket = %s %+v, want open and untouched", v.Status, v.Comments)
	}
}

func TestAPlanRefusedUnderThePassWaitsForTheNextOne(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.autoOpen("changed")
	f.setDispatch(1, false)
	d := f.dispatcher()
	// A person adds a subticket under the pass; the plan is refused and the ticket is left as
	// the person changed it.
	if _, err := f.tickets.Create(f.project, NewTicket{Title: "sub", Parent: id}); err != nil {
		t.Fatal(err)
	}
	f.pass(d)
	if v := f.ticket(id); v.Status != TicketOpen || len(v.Comments) != 0 {
		t.Fatalf("ticket = %s %+v, want open and untouched", v.Status, v.Comments)
	}
	if f.count("started: ") != 0 {
		t.Errorf("told %v, want no start", f.said())
	}
}

func TestAStoppedDispatcherNeverBlocksATicket(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("cancelled")
	f.setDispatch(1, false)
	d := f.dispatcher()
	d.cancel()
	if d.pass() {
		t.Fatal("a pass after Close went on")
	}
	if v := f.ticket(id); v.Status != TicketReady || len(v.Comments) != 0 {
		t.Errorf("ticket = %s %+v, want ready and untouched", v.Status, v.Comments)
	}
}
