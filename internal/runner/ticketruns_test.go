package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gigovich/aigem/internal/agent"
	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/gitx"
	"github.com/gigovich/aigem/internal/llm"
	"github.com/gigovich/aigem/internal/uisession"
)

// fixture is one project whose directory is the repository, with a scripted model behind
// every run.
type fixture struct {
	t        *testing.T
	repo     string
	project  string
	script   *scripted
	runs     *Runs
	tickets  *Tickets
	projects *Projects
	tr       *TicketRuns

	mu   sync.Mutex
	told []string
	// roleModels is what the TicketRuns' Model callback answers; asked is each run's requested model.
	roleModels map[string]string
	asked      []string
}

func newFixture(t *testing.T, repo string) *fixture {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f := &fixture{t: t, repo: repo, script: &scripted{}}
	projects, err := NewProjects(ProjectsConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(projects.Close)
	f.projects = projects
	pv, err := projects.Add(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	f.project = pv.ID
	f.tickets = NewTickets(TicketsConfig{Dir: t.TempDir()})
	open := scriptedOpen(f.script, repo)
	record := func(ctx context.Context, req RunRequest) (*Session, Opened, error) {
		f.mu.Lock()
		f.asked = append(f.asked, req.Model)
		f.mu.Unlock()
		return open(ctx, req)
	}
	if f.runs, err = NewRuns(RunsConfig{Open: record}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.runs.Close)
	f.tr = NewTicketRuns(TicketRunsConfig{
		Runs: f.runs, Tickets: f.tickets, Projects: projects,
		Model:  func(role string) string { return f.roleModels[role] },
		Vision: func(string) bool { return true },
		Finished: func(_ string, v TicketView, reason string) {
			f.mu.Lock()
			f.told = append(f.told, v.Status+": "+reason)
			f.mu.Unlock()
		},
		Planned: func(_ string, v TicketView, comment string) {
			f.mu.Lock()
			f.told = append(f.told, v.Status+": "+comment)
			f.mu.Unlock()
		},
		Approved: func(_ string, v TicketView, summary string) {
			f.mu.Lock()
			f.told = append(f.told, v.Status+": "+summary)
			f.mu.Unlock()
		},
	})
	return f
}

func gitRepo(t *testing.T, branch string) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", branch)
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "commit.gpgsign", "false")
	writeFile(t, dir, "README.md", "hello\n")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "first")
	return dir
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// commitCheck declares a check in the repository and commits it, so main stays clean.
func commitCheck(t *testing.T, repo, check string) {
	t.Helper()
	writeFile(t, repo, ".aigem/project.json", `{"check": "`+check+`"}`)
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-q", "-m", "check")
}

// edit is a reply that writes a file before it answers.
func edit(path, text string, then reply) reply {
	return func(ctx context.Context) (llm.Message, error) {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			return llm.Message{}, err
		}
		return then(ctx)
	}
}

func done(summary string) reply { return call("ticket_done", `{"summary":"`+summary+`"}`) }

// hold is a reply that waits until the turn is cancelled, the way a slow model would.
func hold() reply {
	return func(ctx context.Context) (llm.Message, error) {
		<-ctx.Done()
		return llm.Message{}, ctx.Err()
	}
}

func (s *scripted) left() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.replies)
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func lastComment(v TicketView) string {
	if len(v.Comments) == 0 {
		return ""
	}
	return v.Comments[len(v.Comments)-1].Text
}

func (f *fixture) worktree(id string) string { return filepath.Join(f.repo, ".aigem", "worktrees", id) }

// ready makes a runnable ticket and returns its id.
func (f *fixture) ready(title string) string {
	f.t.Helper()
	return f.readyIn("", title)
}

func (f *fixture) readyIn(repo, title string) string {
	f.t.Helper()
	v, err := f.tickets.Create(f.project, NewTicket{Repo: repo, Title: title, Body: "Do " + title + "."})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.tickets.Update(f.project, v.ID, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		f.t.Fatal(err)
	}
	return v.ID
}

func (f *fixture) start(id string) RunView {
	f.t.Helper()
	v, err := f.tr.Start(context.Background(), f.project, id)
	if err != nil {
		f.t.Fatalf("Start %s: %v", id, err)
	}
	return v
}

// next waits until the ticket has more than n comments and is no longer running.
func (f *fixture) next(id string, n int) TicketView {
	f.t.Helper()
	var v TicketView
	waitUntil(f.t, func() bool {
		var err error
		if v, err = f.tickets.Get(f.project, id); err != nil {
			f.t.Fatal(err)
		}
		return v.Status != TicketRunning && len(v.Comments) > n
	})
	return v
}

// idle waits until the scripted model has answered everything and the run's turn has ended.
func (f *fixture) idle(run string) {
	f.t.Helper()
	waitUntil(f.t, func() bool {
		rv, _ := f.runs.Get(run)
		return f.script.left() == 0 && !rv.Running
	})
	time.Sleep(300 * time.Millisecond)
}

func (f *fixture) toldAbout(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.told {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func TestRunRefusesATicketThatCannotStart(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, gitRepo(t, "main"))
	open, err := f.tickets.Create(f.project, NewTicket{Title: "not ready"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.tr.Start(ctx, f.project, open.ID)
	refusal(t, err, "TCK-1 is not runnable")

	inWay := f.ready("in the way")
	writeFile(t, f.worktree(inWay), "left.txt", "x")
	_, err = f.tr.Start(ctx, f.project, inWay)
	refusal(t, err, "is in the way of the worktree for TCK-2")

	_, err = f.tr.Start(ctx, f.project, f.readyIn("../elsewhere", "outside"))
	refusal(t, err, `"../elsewhere" is not a repository of this project`)

	plain := newFixture(t, t.TempDir())
	_, err = plain.tr.Start(ctx, plain.project, plain.ready("x"))
	refusal(t, err, "is not a git checkout")

	trunk := newFixture(t, gitRepo(t, "trunk"))
	_, err = trunk.tr.Start(ctx, trunk.project, trunk.ready("x"))
	refusal(t, err, "has no main or master branch")
}

func TestADoneTicketIsCommittedCheckedAndMergedIntoMain(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	commitCheck(t, f.repo, "test -f notes.txt")
	id := f.ready("add notes")
	// Through the real write tool and a relative path: the file must land in the worktree.
	f.script.then(call("write_file", `{"path":"notes.txt","content":"notes\n"}`), done("Added notes."),
		say("Finished."))

	v := f.start(id)
	if v.TicketID != id || v.Worktree != f.worktree(id) || v.Branch != "aigem/"+id || v.Mode != ModeAutonomous {
		t.Fatalf("run = %+v", v)
	}
	if _, err := f.tr.Start(context.Background(), f.project, id); err == nil {
		t.Error("a second Run of the same ticket was not refused")
	}
	got := f.next(id, 0)
	if c := lastComment(got); got.Status != TicketDone || !strings.HasPrefix(c, "Added notes.") ||
		!strings.Contains(c, "Merged aigem/TCK-1 into main as ") {
		t.Fatalf("ticket = %s %q", got.Status, c)
	}
	if runGit(t, f.repo, "show", "aigem/"+id+":notes.txt") != "notes" {
		t.Error("the agent's file is not on the ticket's branch")
	}
	if got.Merged != runGit(t, f.repo, "rev-parse", "main") {
		t.Errorf("merged = %q, want main's head", got.Merged)
	}
	if parents := strings.Fields(runGit(t, f.repo, "log", "-1", "--format=%P")); len(parents) != 2 {
		t.Errorf("main's head has parents %v, want a merge commit", parents)
	}
	if subjects := runGit(t, f.repo, "log", "--format=%s", "main"); !strings.Contains(subjects,
		"aigem: add notes (TCK-1, RUN-1)") {
		t.Errorf("main's log = %q, want the run's commit", subjects)
	}
	if runGit(t, f.repo, "show", "main:notes.txt") != "notes" {
		t.Error("the agent's file did not reach main")
	}
	if pathExists(f.worktree(id)) {
		t.Error("the worktree was kept after the merge")
	}
	if runGit(t, f.repo, "branch", "--list", "aigem/"+id) == "" {
		t.Error("the branch was deleted after the merge")
	}
	if rv, _ := f.runs.Get(v.ID); rv.Live {
		t.Error("the run is still live after the merge")
	}
	if !f.toldAbout("done: Added notes.") {
		t.Errorf("finished callbacks = %v", f.told)
	}
}

func TestBashReachesATicketRunOnlyWhenItsProjectAllowsIt(t *testing.T) {
	for _, shell := range []bool{false, true} {
		f := newFixture(t, gitRepo(t, "main"))
		if _, err := f.projects.SetDispatch(f.project, nil, nil, &shell); err != nil {
			t.Fatal(err)
		}
		id := f.ready("make notes")
		f.script.then(call("bash", `{"cmd":"echo notes > notes.txt"}`), done("Made notes."), say("Finished."))
		f.start(id)
		f.next(id, 0)
		if _, err := os.Stat(filepath.Join(f.repo, "notes.txt")); (err == nil) != shell {
			t.Errorf("shell %v: notes.txt on main = %v", shell, err == nil)
		}
	}
}

func TestATurnWithoutTicketDoneBlocksAndTheNextTurnIsEvaluatedAgain(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("pick a database")
	f.script.then(say("Which database should I use?"))
	v := f.start(id)
	got := f.next(id, 0)
	if got.Status != TicketBlocked || got.MergePending || lastComment(got) != "Which database should I use?" {
		t.Fatalf("ticket = %s %q", got.Status, lastComment(got))
	}
	if rv, _ := f.runs.Get(v.ID); !rv.Live || !pathExists(f.worktree(id)) {
		t.Fatal("a blocked ticket lost its run or its worktree")
	}
	if st := runGit(t, f.repo, "status", "--porcelain"); st != "" {
		t.Errorf("the nested worktree shows in the main checkout: %q", st)
	}

	f.script.then(edit(filepath.Join(f.worktree(id), "db.txt"), "sqlite\n", done("Used SQLite.")), say("Done."))
	if err := f.runs.Apply(v.ID, RunOp{Op: OpSubmit, Text: "Use SQLite."}); err != nil {
		t.Fatal(err)
	}
	got = f.next(id, 1)
	if got.Status != TicketDone || len(got.Runs) != 1 {
		t.Fatalf("after the second turn = %s, runs %v", got.Status, got.Runs)
	}
}

// reading is n distinct read-only calls that change nothing.
func reading(n int) []reply {
	var out []reply
	for i := range n {
		out = append(out, call("list_dir", fmt.Sprintf(`{"path":".","n":%d}`, i)))
	}
	return out
}

func TestARunGoesOnPastFortyRoundsInOneTurn(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("big change")
	f.script.then(reading(50)...)
	f.script.then(edit(filepath.Join(f.worktree(id), "big.txt"), "big\n", done("Finished.")), say("Done."))
	f.start(id)
	got := f.next(id, 0)
	if got.Status != TicketDone || len(got.Comments) != 1 {
		t.Fatalf("ticket = %s %q", got.Status, lastComment(got))
	}
}

func TestARepeatedCallBudgetStopBlocks(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("loop")
	for range agent.DefaultBudgetMaxRepeatedToolCalls + 1 {
		f.script.then(call("list_dir", `{"path":"."}`))
	}
	f.start(id)
	got := f.next(id, 0)
	if got.Status != TicketBlocked || !strings.HasPrefix(lastComment(got), "Budget exhausted: repeated") {
		t.Fatalf("ticket = %s %q", got.Status, lastComment(got))
	}
}

func TestAQuestionAfterAnAutomaticContinueBlocks(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("pick a database")
	f.script.then(say(""), say(""))
	f.script.then(say("Which database should I use?"))
	f.start(id)
	got := f.next(id, 0)
	if got.Status != TicketBlocked || lastComment(got) != "Which database should I use?" {
		t.Fatalf("ticket = %s %q", got.Status, lastComment(got))
	}
}

func TestARunThatMakesNoProgressBlocksWithItsWrapUp(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("endless reading")
	last := "Still left: tests."
	f.script.then(reading(agent.RunBudgetMaxIdleRounds)...)
	f.script.then(say(last))
	f.start(id)
	got := f.next(id, 0)
	if c := lastComment(got); got.Status != TicketBlocked || c != last || f.script.left() != 0 {
		t.Fatalf("ticket = %s, %q, %d replies left", got.Status, c, f.script.left())
	}
}

func TestARunThatKeepsAnsweringEmptyBlocksAfterTheCap(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("quiet change")
	for range maxAutoContinues + 1 {
		f.script.then(say(""), say(""))
	}
	f.start(id)
	got := f.next(id, 0)
	c := lastComment(got)
	if got.Status != TicketBlocked || !strings.Contains(c, "empty answer") || !strings.Contains(c, "**To unblock:**") ||
		f.script.left() != 0 {
		t.Fatalf("ticket = %s, %q, %d replies left", got.Status, c, f.script.left())
	}
}

func TestTicketDoneOnATicketAPersonClosedChangesNothing(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("closed under it")
	f.script.then(say("Which one?"))
	v := f.start(id)
	f.next(id, 0)
	if _, err := f.tickets.Update(f.project, id, TicketPatch{Status: ptr(TicketClosed)}); err != nil {
		t.Fatal(err)
	}

	f.script.then(edit(filepath.Join(f.worktree(id), "x.txt"), "x\n", done("Did it anyway.")), say("ok"))
	if err := f.runs.Apply(v.ID, RunOp{Op: OpSubmit, Text: "go on"}); err != nil {
		t.Fatal(err)
	}
	f.idle(v.ID)
	got, _ := f.tickets.Get(f.project, id)
	if got.Status != TicketClosed || len(got.Comments) != 1 {
		t.Errorf("ticket = %s with %d comments, want closed and untouched", got.Status, len(got.Comments))
	}
	if runGit(t, f.repo, "rev-list", "--count", "main") != "1" {
		t.Error("main moved for a closed ticket")
	}
	if strings.Contains(runGit(t, f.repo, "log", "--format=%s", "aigem/"+id), "aigem:") {
		t.Error("the run's work was committed for a closed ticket")
	}
}

func TestTicketDoneThenAnInterruptedTurnIsNotDone(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("half")
	f.script.then(done("Done, I think."), hold())
	v := f.start(id)
	waitUntil(t, func() bool { return f.script.left() == 0 })
	if err := f.runs.Apply(v.ID, RunOp{Op: OpInterrupt}); err != nil {
		t.Fatal(err)
	}
	got := f.next(id, 0)
	if got.Status != TicketBlocked || lastComment(got) != "interrupted" {
		t.Fatalf("ticket = %s %q", got.Status, lastComment(got))
	}
	if runGit(t, f.repo, "rev-list", "--count", "main") != "1" {
		t.Error("an interrupted turn was merged")
	}
}

func TestAFailingCheckBlocksWithTheEndOfItsOutput(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	commitCheck(t, f.repo, "echo checking; echo broken >&2; exit 3")
	id := f.ready("break it")
	f.script.then(done("Tried."), say("ok"))
	f.start(id)
	got := f.next(id, 0)
	if c := lastComment(got); got.Status != TicketBlocked || got.MergePending ||
		!strings.Contains(c, "exit status 3") || !strings.Contains(c, "broken") {
		t.Fatalf("ticket = %s %q", got.Status, c)
	}
	if strings.Contains(runGit(t, f.repo, "log", "--format=%s", "main"), "Merge") {
		t.Error("a failed check was merged")
	}
}

func TestTheMainCheckoutMustBeCleanAndOnMain(t *testing.T) {
	dirty := newFixture(t, gitRepo(t, "main"))
	writeFile(t, dirty.repo, "scratch.txt", "mine\n")
	id := dirty.ready("a")
	dirty.script.then(edit(filepath.Join(dirty.worktree(id), "a.txt"), "a\n", done("Wrote a.")), say("ok"))
	dirty.start(id)
	got := dirty.next(id, 0)
	if c := lastComment(got); got.Status != TicketBlocked || !got.MergePending ||
		!strings.HasPrefix(c, "the main checkout has uncommitted changes") ||
		!strings.Contains(c, "The agent's summary: Wrote a.") {
		t.Fatalf("dirty = %s %v %q", got.Status, got.MergePending, c)
	}
	if runGit(t, dirty.repo, "rev-list", "--count", "main") != "1" {
		t.Error("main moved although the checkout was dirty")
	}

	moved := newFixture(t, gitRepo(t, "main"))
	runGit(t, moved.repo, "checkout", "-q", "-b", "feature")
	id = moved.ready("b")
	moved.script.then(edit(filepath.Join(moved.worktree(id), "b.txt"), "b\n", done("Wrote b.")), say("ok"))
	moved.start(id)
	got = moved.next(id, 0)
	if !got.MergePending || !strings.HasPrefix(lastComment(got), "the main checkout is on feature, not main") {
		t.Fatalf("moved = %q", lastComment(got))
	}
}

func TestAConflictIsAbortedAndNamesTheFiles(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("reword")
	wt := f.worktree(id)
	f.script.then(func(ctx context.Context) (llm.Message, error) {
		if err := os.WriteFile(filepath.Join(wt, "README.md"), []byte("theirs\n"), 0o644); err != nil {
			return llm.Message{}, err
		}
		if err := os.WriteFile(filepath.Join(f.repo, "README.md"), []byte("ours\n"), 0o644); err != nil {
			return llm.Message{}, err
		}
		if out, err := exec.Command("git", "-C", f.repo, "commit", "-qam", "ours").CombinedOutput(); err != nil {
			return llm.Message{}, fmt.Errorf("%w: %s", err, out)
		}
		return done("Reworded.")(ctx)
	}, say("ok"))
	f.start(id)
	got := f.next(id, 0)
	want := "merging aigem/TCK-1 into main conflicts in: README.md"
	if !got.MergePending || !strings.HasPrefix(lastComment(got), want) {
		t.Fatalf("ticket = %q, want it to start with %q", lastComment(got), want)
	}
	if st := runGit(t, f.repo, "status", "--porcelain"); st != "" {
		t.Errorf("the main checkout is left with %q", st)
	}
	if pathExists(filepath.Join(f.repo, ".git", "MERGE_HEAD")) {
		t.Error("the merge was not aborted")
	}
}

func TestARestartBlocksTheTicketAndRunReusesItsWorktree(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("left behind")
	if err := gitx.WorktreeAdd(ctx, f.repo, f.worktree(id), "aigem/"+id, "main"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.worktree(id), "half.txt", "half\n")
	runGit(t, f.worktree(id), "add", "-A")
	runGit(t, f.worktree(id), "commit", "-q", "-m", "half done")
	if _, err := f.tickets.Start(f.project, id, "RUN-7"); err != nil {
		t.Fatal(err)
	}

	f.tr.Recover()
	got, err := f.tickets.Get(f.project, id)
	if err != nil || got.Status != TicketBlocked || lastComment(got) != "the daemon restarted" {
		t.Fatalf("after recovery = %s %q, %v", got.Status, lastComment(got), err)
	}
	if !pathExists(f.worktree(id)) {
		t.Error("recovery removed the worktree")
	}

	if _, err := f.tickets.Update(f.project, id, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		t.Fatal(err)
	}
	f.script.then(say("Picking up where it stopped."))
	v := f.start(id)
	if v.Worktree != f.worktree(id) {
		t.Errorf("worktree = %q, want the one the earlier run left", v.Worktree)
	}
	if !strings.Contains(runGit(t, f.repo, "log", "--format=%s", "aigem/"+id), "half done") {
		t.Error("the earlier run's commit is gone")
	}
	got = f.next(id, 1)
	if !slices.Equal(got.Runs, []string{"RUN-7", v.ID}) {
		t.Errorf("runs = %v", got.Runs)
	}
}

func TestTicketDoneRecordsTheLastSummary(t *testing.T) {
	tr := &ticketRun{}
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() { tr.record(fmt.Sprint(i)) })
	}
	wg.Wait()
	if got := tr.summary.Load(); got == nil || len(*got) == 0 || len(*got) > 2 {
		t.Fatalf("after concurrent calls the summary is %v", got)
	}
	tr.record("first")
	tr.record("second")
	if got := tr.summary.Load(); got == nil || *got != "second" {
		t.Errorf("summary = %v, want the last one", got)
	}
}

func (f *fixture) ticketRun(run string) *ticketRun {
	f.t.Helper()
	f.tr.mu.Lock()
	defer f.tr.mu.Unlock()
	tr := f.tr.byRun[run]
	if tr == nil {
		f.t.Fatalf("no ticket run for %s", run)
	}
	return tr
}

// turn delivers a simulated turn event to a ticket run, as the session of the
// moment would: with the generation the run is currently driven under.
func (f *fixture) turn(tr *ticketRun, ev uisession.Event) {
	f.t.Helper()
	tr.mu.Lock()
	gen := tr.gen
	tr.mu.Unlock()
	f.tr.onTurn(tr, gen, ev)
}

func TestADuplicateTurnEndChangesNothing(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	writeFile(t, f.repo, "scratch.txt", "mine\n")
	id := f.ready("twice")
	f.script.then(edit(filepath.Join(f.worktree(id), "a.txt"), "a\n", done("Wrote a.")), say("ok"))
	v := f.start(id)
	tr := f.ticketRun(v.ID)
	got := f.next(id, 0)
	if !got.MergePending {
		t.Fatalf("ticket = %s %q, want blocked on the merge", got.Status, lastComment(got))
	}
	f.idle(v.ID)

	if err := os.Remove(filepath.Join(f.repo, "scratch.txt")); err != nil {
		t.Fatal(err)
	}
	f.turn(tr, uisession.Event{Kind: uisession.KindTurnEnd, Text: "ok"})
	tr.record("Wrote a again.")
	f.turn(tr, uisession.Event{Kind: uisession.KindTurnEnd, Text: "ok"})
	again, _ := f.tickets.Get(f.project, id)
	if again.Status != TicketBlocked || len(again.Comments) != 1 {
		t.Errorf("a duplicate turn end left %s with %d comments", again.Status, len(again.Comments))
	}
	if runGit(t, f.repo, "rev-list", "--count", "main") != "1" {
		t.Error("a duplicate turn end merged")
	}

	merged := f.ready("merged")
	f.script.then(edit(filepath.Join(f.worktree(merged), "b.txt"), "b\n", done("Wrote b.")), say("ok"))
	v = f.start(merged)
	tr = f.ticketRun(v.ID)
	if got := f.next(merged, 0); got.Status != TicketDone {
		t.Fatalf("ticket = %s %q", got.Status, lastComment(got))
	}
	head := runGit(t, f.repo, "rev-parse", "main")
	tr.record("Wrote b again.")
	f.turn(tr, uisession.Event{Kind: uisession.KindTurnEnd, Text: "ok"})
	if again, _ := f.tickets.Get(f.project, merged); len(again.Comments) != 1 {
		t.Errorf("a duplicate turn end wrote %q", lastComment(again))
	}
	if runGit(t, f.repo, "rev-parse", "main") != head {
		t.Error("a duplicate turn end merged twice")
	}
}

func TestStoppingTheDrivingRunBlocksTheTicketOnce(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("long")
	f.script.then(hold())
	v := f.start(id)
	waitUntil(t, func() bool { rv, _ := f.runs.Get(v.ID); return rv.Running })

	if err := f.tr.Stop(v.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := f.tickets.Get(f.project, id)
	if got.Status != TicketBlocked || len(got.Comments) != 1 || lastComment(got) != "stopped by a person" {
		t.Fatalf("ticket = %s %v", got.Status, got.Comments)
	}
	if rv, _ := f.runs.Get(v.ID); rv.Live || rv.Status != RunClosed {
		t.Errorf("run = %+v, want closed", rv)
	}
	if !pathExists(f.worktree(id)) {
		t.Error("Stop removed the worktree")
	}
	time.Sleep(200 * time.Millisecond)
	if again, _ := f.tickets.Get(f.project, id); len(again.Comments) != 1 {
		t.Errorf("a late turn end wrote %q", lastComment(again))
	}
}

func TestStoppingDuringTheCheckKillsItAndLeavesOneComment(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	commitCheck(t, f.repo, "sleep 30")
	id := f.ready("slow check")
	f.script.then(edit(filepath.Join(f.worktree(id), "s.txt"), "s\n", done("Slow.")), say("ok"))
	v := f.start(id)
	waitUntil(t, func() bool {
		out, _ := exec.Command("git", "-C", f.repo, "log", "-1", "--format=%s", "aigem/"+id).Output()
		return strings.HasPrefix(string(out), "aigem: ")
	})

	began := time.Now()
	if err := f.tr.Stop(v.ID); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("Stop during a check took %s", took)
	}
	got, _ := f.tickets.Get(f.project, id)
	if got.Status != TicketBlocked || len(got.Comments) != 1 || lastComment(got) != "stopped by a person" {
		t.Fatalf("ticket = %s %v", got.Status, got.Comments)
	}
}

func TestStoppingDuringAMergeLeavesMainConsistent(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	marker := filepath.Join(t.TempDir(), "merging")
	hooks := filepath.Join(f.repo, ".git", "hooks")
	writeFile(t, hooks, "pre-merge-commit", "#!/bin/sh\ntouch '"+marker+"'\nsleep 2\n")
	if err := os.Chmod(filepath.Join(hooks, "pre-merge-commit"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, f.repo, "config", "core.hooksPath", hooks)
	id := f.ready("slow merge")
	f.script.then(edit(filepath.Join(f.worktree(id), "m.txt"), "m\n", done("Merged slowly.")), say("ok"))
	v := f.start(id)
	waitUntil(t, func() bool { return pathExists(marker) })

	if err := f.tr.Stop(v.ID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"MERGE_HEAD", "index.lock"} {
		if pathExists(filepath.Join(f.repo, ".git", name)) {
			t.Errorf("%s was left in the main checkout", name)
		}
	}
	got, _ := f.tickets.Get(f.project, id)
	merged := runGit(t, f.repo, "rev-list", "--count", "main") != "1"
	if merged != (got.Status == TicketDone) {
		t.Errorf("main merged = %v, but the ticket is %s", merged, got.Status)
	}
}

// A pause stops the turn and keeps the run: its id, its ticket, its worktree and
// its tools, and the ticket is left running so the paused run still owns it. The
// resume then continues with exactly one new turn over the saved conversation -
// not the startup scenario again, and no second run id joining the ticket.
func TestAPausedTicketRunKeepsItsTicketAndResumesWithOneTurn(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	commitCheck(t, f.repo, "test -f r.txt")
	id := f.ready("paused mid-turn")
	f.script.then(hold())
	v := f.start(id)
	// The model is inside its reply, so the pause interrupts a turn in flight.
	waitUntil(t, func() bool { return f.script.left() == 0 })

	if err := f.tr.Pause(v.ID); err != nil {
		t.Fatal(err)
	}
	rv, _ := f.runs.Get(v.ID)
	if rv.Status != RunPaused || rv.Live || rv.Running {
		t.Fatalf("run = %+v, want paused and not live", rv)
	}
	if rv.ID != v.ID || rv.TicketID != id || rv.Worktree != f.worktree(id) {
		t.Fatalf("run = %+v, want the same id, ticket and worktree", rv)
	}
	got, _ := f.tickets.Get(f.project, id)
	if got.Status != TicketRunning || len(got.Comments) != 0 {
		t.Fatalf("ticket = %s with %d comments, want it kept running and untouched", got.Status, len(got.Comments))
	}
	time.Sleep(200 * time.Millisecond)
	if again, _ := f.tickets.Get(f.project, id); len(again.Comments) != 0 {
		t.Errorf("a late turn end wrote %q to a paused run's ticket", lastComment(again))
	}

	// The work of the resumed turn: a file, then the ticket's done.
	f.script.then(edit(filepath.Join(f.worktree(id), "r.txt"), "r\n", done("Done after resume.")), say("ok"))
	back, err := f.tr.Resume(context.Background(), v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if back.ID != v.ID || back.TicketID != id || back.Worktree != f.worktree(id) || !back.Live {
		t.Fatalf("resumed run = %+v, want the same run live again", back)
	}
	got, _ = f.tickets.Get(f.project, id)
	if got.Status != TicketRunning || !slices.Equal(got.Runs, []string{v.ID}) {
		t.Errorf("ticket = %s runs %v, want the one paused run still driving it", got.Status, got.Runs)
	}

	f.idle(v.ID)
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
		t.Errorf("the run had %d turns, want the interrupted one and exactly one resumed", starts)
	}
	if len(told) != 2 || !strings.Contains(told[0], "# "+id) || !strings.Contains(told[0], ticketRule) {
		t.Errorf("the run's conversation = %q, want its own first message kept", told)
	}
	if len(told) == 2 && (!strings.Contains(told[1], "paused and resumed") || strings.Contains(told[1], ticketRule)) {
		t.Errorf("the resume message = %q, want one word of continuation and no replayed start", told[1])
	}

	got = f.next(id, 0)
	if got.Status != TicketDone || !strings.HasPrefix(lastComment(got), "Done after resume.") {
		t.Fatalf("ticket = %s %q", got.Status, lastComment(got))
	}
	if runGit(t, f.repo, "show", "main:r.txt") != "r" {
		t.Error("the resumed run's work did not reach main")
	}
	if rv, _ := f.runs.Get(v.ID); rv.Live || rv.Status != RunClosed {
		t.Errorf("run after the delivery = %+v, want closed", rv)
	}
}

// A paused run whose ticket is no longer its to drive - it was finished, or it
// passed to a new run - is not resumed: the run is closed for good rather than
// left paused to come back over a ticket that is not its, and the conflict is
// reported to the caller.
func TestResumeRefusesATicketThePausedRunNoLongerDrives(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("finished under the pause")
	f.script.then(hold())
	v := f.start(id)
	waitUntil(t, func() bool { return f.script.left() == 0 })
	if err := f.tr.Pause(v.ID); err != nil {
		t.Fatal(err)
	}
	// The ticket is finished while the run is paused - by a recovery or another
	// coordinator, the ways a ticket leaves its paused run.
	if _, err := f.tickets.Finish(f.project, id, v.ID, TicketDone, "done under the pause", false, ""); err != nil {
		t.Fatal(err)
	}

	if _, err := f.tr.Resume(ctx, v.ID); !errors.Is(err, ErrRunState) {
		t.Errorf("Resume after the ticket was finished = %v, want a state conflict", err)
	}
	if rv, _ := f.runs.Get(v.ID); rv.Live || rv.Status != RunClosed {
		t.Errorf("run = %+v, want the run closed for good rather than left paused", rv)
	}
	if _, err := f.tr.Resume(ctx, v.ID); !errors.Is(err, ErrRunState) {
		t.Errorf("a second Resume = %v, want the same state conflict", err)
	}
	if got, _ := f.tickets.Get(f.project, id); got.Status != TicketDone || len(got.Comments) != 1 {
		t.Errorf("ticket = %s with %d comments, want the finish left as it is", got.Status, len(got.Comments))
	}
	if runGit(t, f.repo, "rev-list", "--count", "main") != "1" {
		t.Error("main moved for a run that lost its ticket")
	}

	// The same refusal when the ticket passed to a new run in between.
	got := newFixture(t, gitRepo(t, "main"))
	handed := got.ready("handed over")
	got.script.then(hold())
	a := got.start(handed)
	waitUntil(t, func() bool { return got.script.left() == 0 })
	if err := got.tr.Pause(a.ID); err != nil {
		got.t.Fatal(err)
	}
	// Stopping lets the ticket go; a person reopens it and a new run takes it.
	if err := got.tr.Stop(a.ID); err != nil {
		got.t.Fatal(err)
	}
	for _, st := range []string{TicketOpen, TicketReady} {
		if _, err := got.tickets.Update(got.project, handed, TicketPatch{Status: ptr(st)}); err != nil {
			got.t.Fatal(err)
		}
	}
	got.script.then(hold())
	b := got.start(handed)
	waitUntil(t, func() bool { return got.script.left() == 0 })

	if _, err := got.tr.Resume(ctx, a.ID); !errors.Is(err, ErrRunState) {
		t.Errorf("Resume after the handover = %v, want a state conflict", err)
	}
	if rv, _ := got.runs.Get(a.ID); rv.Live || rv.Status != RunClosed {
		t.Errorf("the paused run = %+v, want it closed for good", rv)
	}
	if rv, _ := got.runs.Get(b.ID); !rv.Live || !rv.Running {
		t.Errorf("the new run = %+v, want it left working on the ticket", rv)
	}
	if tk, _ := got.tickets.Get(got.project, handed); tk.Status != TicketRunning ||
		!slices.Equal(tk.Runs, []string{a.ID, b.ID}) {
		t.Errorf("ticket = %s runs %v, want the new run driving it", tk.Status, tk.Runs)
	}
}

// A pause during the delivery's check cancels the check: the killed check
// neither blocks nor merges, and the ticket is left running for the resume.
// The resumed run then delivers what the interrupted check left in the
// worktree - the commit that had already been made.
func TestAPauseDuringTheCheckLeavesTheTicketForResume(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	// The check signals that it began, then sleeps unless the test lets it
	// through: the pause lands inside the sleep, and the resumed delivery's
	// check passes at once.
	began := filepath.Join(t.TempDir(), "check-started")
	gate := filepath.Join(t.TempDir(), "resume-ok")
	commitCheck(t, f.repo, "touch "+began+"; [ -f "+gate+" ] || sleep 30")
	id := f.ready("raced the check")
	f.script.then(edit(filepath.Join(f.worktree(id), "s.txt"), "s\n", done("Slow.")), say("ok"))
	v := f.start(id)
	waitUntil(t, func() bool { return pathExists(began) })

	pausedAt := time.Now()
	if err := f.tr.Pause(v.ID); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(pausedAt); took > 10*time.Second {
		t.Errorf("Pause during a check took %s", took)
	}
	got, _ := f.tickets.Get(f.project, id)
	if got.Status != TicketRunning || len(got.Comments) != 0 {
		t.Fatalf("ticket = %s %q, want it left running and untouched by the killed check", got.Status, lastComment(got))
	}
	if rv, _ := f.runs.Get(v.ID); rv.Status != RunPaused || rv.Live {
		t.Errorf("run = %+v, want paused", rv)
	}

	// The resumed run delivers the work the killed check left behind.
	writeFile(t, filepath.Dir(gate), filepath.Base(gate), "ok\n")
	f.script.then(done("Done after resume."), say("ok"))
	if _, err := f.tr.Resume(context.Background(), v.ID); err != nil {
		t.Fatal(err)
	}
	f.idle(v.ID)
	got = f.next(id, 0)
	if got.Status != TicketDone || !strings.HasPrefix(lastComment(got), "Done after resume.") {
		t.Fatalf("ticket = %s %q", got.Status, lastComment(got))
	}
	if runGit(t, f.repo, "show", "main:s.txt") != "s" {
		t.Error("the work committed before the pause did not reach main")
	}
}

// A merge that has begun is not cancelled by a pause: it finishes, the ticket
// is done, and the pause - arriving at a run already closed by the delivery -
// is the state conflict the registry reports.
func TestAPauseThatLosesToTheMergeIsAStateConflict(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	marker := filepath.Join(t.TempDir(), "merging")
	hooks := filepath.Join(f.repo, ".git", "hooks")
	writeFile(t, hooks, "pre-merge-commit", "#!/bin/sh\ntouch '"+marker+"'\nsleep 2\n")
	if err := os.Chmod(filepath.Join(hooks, "pre-merge-commit"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, f.repo, "config", "core.hooksPath", hooks)
	id := f.ready("slow merge under a pause")
	f.script.then(edit(filepath.Join(f.worktree(id), "m.txt"), "m\n", done("Merged slowly.")), say("ok"))
	v := f.start(id)
	waitUntil(t, func() bool { return pathExists(marker) })

	if err := f.tr.Pause(v.ID); !errors.Is(err, ErrRunState) {
		t.Errorf("Pause during a merge = %v, want a state conflict", err)
	}
	got, _ := f.tickets.Get(f.project, id)
	if got.Status != TicketDone {
		t.Errorf("ticket = %s, want the merge to have finished it", got.Status)
	}
	if rv, _ := f.runs.Get(v.ID); rv.Live || rv.Status != RunClosed {
		t.Errorf("run = %+v, want closed", rv)
	}
	if runGit(t, f.repo, "show", "main:m.txt") != "m" {
		t.Error("the merge did not reach main")
	}
	for _, name := range []string{"MERGE_HEAD", "index.lock"} {
		if pathExists(filepath.Join(f.repo, ".git", name)) {
			t.Errorf("%s was left in the main checkout", name)
		}
	}
}

func TestDeletingTheDrivingRunBlocksTheTicket(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("ask")
	f.script.then(hold())
	v := f.start(id)
	waitUntil(t, func() bool { rv, _ := f.runs.Get(v.ID); return rv.Running })

	if err := f.tr.Remove(v.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := f.tickets.Get(f.project, id)
	if got.Status != TicketBlocked || len(got.Comments) != 1 || lastComment(got) != "the run was deleted" {
		t.Fatalf("ticket = %s %v", got.Status, got.Comments)
	}
	if _, err := f.runs.Get(v.ID); !errors.Is(err, ErrNoRun) {
		t.Errorf("run after delete = %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if again, _ := f.tickets.Get(f.project, id); len(again.Comments) != 1 {
		t.Errorf("a late turn end wrote %q", lastComment(again))
	}
}

// The conditional delete a person working through a list of runs asks for: a
// live run is refused before the coordinator lets go of anything, so a stale
// tab pressing delete on a running run leaves the ticket attached to the run
// still driving it. Once the run has paused, the delete goes through and the
// ticket is blocked for whoever picks it up next.
func TestRemoveInactiveRefusesALiveRunAndTakesAPausedOne(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("settled first")
	f.script.then(hold())
	v := f.start(id)
	waitUntil(t, func() bool { rv, _ := f.runs.Get(v.ID); return rv.Running })

	if err := f.tr.RemoveInactive(v.ID); !errors.Is(err, ErrRunState) {
		t.Fatalf("RemoveInactive on a live run = %v, want a state conflict", err)
	}
	got, _ := f.tickets.Get(f.project, id)
	if got.Status != TicketRunning || !slices.Equal(got.Runs, []string{v.ID}) {
		t.Fatalf("ticket = %s runs %v, want the live run still driving it", got.Status, got.Runs)
	}
	if rv, _ := f.runs.Get(v.ID); !rv.Live {
		t.Errorf("run after the refused delete = %+v, want still live", rv)
	}

	if err := f.tr.Pause(v.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.tr.RemoveInactive(v.ID); err != nil {
		t.Fatalf("RemoveInactive on a paused run: %v", err)
	}
	got, _ = f.tickets.Get(f.project, id)
	if got.Status != TicketBlocked || len(got.Comments) != 1 || lastComment(got) != "the run was deleted" {
		t.Fatalf("ticket = %s %v", got.Status, got.Comments)
	}
	if _, err := f.runs.Get(v.ID); !errors.Is(err, ErrNoRun) {
		t.Errorf("run after delete = %v", err)
	}
}

func TestRetryMergeWaitsForACleanCheckout(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, gitRepo(t, "main"))
	writeFile(t, f.repo, "scratch.txt", "mine\n")
	id := f.ready("retry")
	f.script.then(edit(filepath.Join(f.worktree(id), "r.txt"), "r\n", done("Wrote r.")), say("ok"))
	v := f.start(id)
	f.next(id, 0)

	_, err := f.tr.Merge(ctx, f.project, id)
	refusal(t, err, "the main checkout has uncommitted changes")
	if err := os.Remove(filepath.Join(f.repo, "scratch.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.worktree(id), "stray.txt", "a person's edit\n")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	got, err := f.tr.Merge(cancelled, f.project, id)
	if err != nil || got.Status != TicketDone ||
		!strings.HasPrefix(lastComment(got), "Merged aigem/TCK-1 into main as ") {
		t.Fatalf("retry = %s %q, %v", got.Status, lastComment(got), err)
	}
	if !strings.Contains(lastComment(got), "The worktree was kept at ") || !pathExists(f.worktree(id)) {
		t.Errorf("a worktree with changes was not kept: %q", lastComment(got))
	}
	if rv, _ := f.runs.Get(v.ID); rv.Live {
		t.Error("the run is still live after the retried merge")
	}
	_, err = f.tr.Merge(ctx, f.project, id)
	refusal(t, err, "TCK-1 is not waiting for a merge")
}

func TestAMergedBranchIsListedAsMerged(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("merge me")
	f.script.then(edit(filepath.Join(f.worktree(id), "a.txt"), "a\n", done("A.")), say("ok"))
	v := f.start(id)
	f.next(id, 0)
	list, err := f.tr.Worktrees(ctx, f.project)
	if err != nil || len(list) != 1 {
		t.Fatalf("worktrees = %+v, %v", list, err)
	}
	if w := list[0]; w.State != "merged" || w.Path != "" || w.Run != v.ID {
		t.Errorf("worktree = %+v, want the kept branch as merged", w)
	}
}

func TestWorktreesAreListedAndDiscardedOnceTheirRunIsGone(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("discard me")
	f.script.then(say("Stuck."))
	v := f.start(id)
	f.next(id, 0)

	list, err := f.tr.Worktrees(ctx, f.project)
	if err != nil || len(list) != 1 {
		t.Fatalf("worktrees = %+v, %v", list, err)
	}
	if w := list[0]; w.Name != id || w.Ticket != id || w.Run != v.ID || w.State != "running" || w.Path == "" {
		t.Fatalf("worktree = %+v", w)
	}
	refusal(t, f.tr.Discard(ctx, f.project, id), "stop it first")
	if err := f.tr.Stop(v.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ = f.tr.Worktrees(ctx, f.project); list[0].State != "kept" {
		t.Errorf("state after Stop = %q, want kept", list[0].State)
	}
	if err := f.tr.Discard(ctx, f.project, id); err != nil {
		t.Fatal(err)
	}
	if list, _ = f.tr.Worktrees(ctx, f.project); len(list) != 0 || pathExists(f.worktree(id)) {
		t.Errorf("after discard = %+v", list)
	}
	if err := f.tr.Discard(ctx, f.project, "TCK-9"); !errors.Is(err, ErrNoWorktree) {
		t.Errorf("discard of an unknown name = %v", err)
	}

	if _, err := f.tickets.Update(f.project, id, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		t.Fatal(err)
	}
	f.script.then(say("Stuck again."))
	if again := f.start(id); again.ID == v.ID {
		t.Error("a new Run reused the old run")
	}
}

func TestCloseKillsADeliveryInFlightAndLeavesTheTicketForRecovery(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	commitCheck(t, f.repo, "sleep 30")
	id := f.ready("closing")
	f.script.then(edit(filepath.Join(f.worktree(id), "c.txt"), "c\n", done("Closing.")), say("ok"))
	f.start(id)
	waitUntil(t, func() bool {
		out, _ := exec.Command("git", "-C", f.repo, "log", "-1", "--format=%s", "aigem/"+id).Output()
		return strings.HasPrefix(string(out), "aigem: ")
	})

	began := time.Now()
	f.tr.Close()
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("Close waited %s for a check", took)
	}
	if got, _ := f.tickets.Get(f.project, id); got.Status != TicketRunning || len(got.Comments) != 0 {
		t.Fatalf("after Close = %s %v, want running and untouched", got.Status, got.Comments)
	}
	if _, err := f.tr.Start(context.Background(), f.project, f.ready("late")); !errors.Is(err, ErrRunsClosed) {
		t.Errorf("Start after Close = %v", err)
	}
	f.runs.Close()
	f.tr.Recover()
	got, _ := f.tickets.Get(f.project, id)
	if got.Status != TicketBlocked || lastComment(got) != "the daemon restarted" {
		t.Errorf("after recovery = %s %q", got.Status, lastComment(got))
	}
}

func TestATicketThatLeftRunningDuringTheCheckIsNotMerged(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	release := filepath.Join(t.TempDir(), "release")
	commitCheck(t, f.repo, "while [ ! -f "+release+" ]; do sleep 0.05; done")
	id := f.ready("left")
	f.script.then(edit(filepath.Join(f.worktree(id), "l.txt"), "l\n", done("Left.")), say("ok"))
	v := f.start(id)
	tr := f.ticketRun(v.ID)
	waitUntil(t, func() bool {
		out, _ := exec.Command("git", "-C", f.repo, "log", "-1", "--format=%s", "aigem/"+id).Output()
		return strings.HasPrefix(string(out), "aigem: ")
	})

	if _, err := f.tickets.Finish(f.project, id, v.ID, TicketBlocked, "a person took it", false, ""); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Dir(release), "release", "")
	waitUntil(t, func() bool {
		if !tr.mu.TryLock() {
			return false
		}
		tr.mu.Unlock()
		return true
	})
	if runGit(t, f.repo, "rev-list", "--count", "main") != "2" {
		t.Error("a ticket that left running was merged")
	}
	if got, _ := f.tickets.Get(f.project, id); got.Status != TicketBlocked || len(got.Comments) != 1 {
		t.Errorf("ticket = %s %v", got.Status, got.Comments)
	}
}

func TestRunClosesTheIdleRunATicketLeftAndStartsANewOne(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("stuck")
	f.script.then(say("Stuck."))
	old := f.start(id)
	f.next(id, 0)
	if _, err := f.tickets.Update(f.project, id, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		t.Fatal(err)
	}
	f.script.then(edit(filepath.Join(f.worktree(id), "fix.txt"), "fixed\n", done("Fixed.")), say("Done."))
	v := f.start(id)
	got := f.next(id, 1)
	if rv, _ := f.runs.Get(old.ID); rv.Live {
		t.Error("the old run is still live")
	}
	if got.Status != TicketDone || len(got.Comments) != 2 || !slices.Equal(got.Runs, []string{old.ID, v.ID}) {
		t.Fatalf("ticket = %s, runs %v, comments %d", got.Status, got.Runs, len(got.Comments))
	}
}

func TestRunWaitsForARunInTheMiddleOfAPersonsTurn(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("stuck")
	f.script.then(say("Stuck."))
	old := f.start(id)
	f.next(id, 0)
	if _, err := f.tickets.Update(f.project, id, TicketPatch{Status: ptr(TicketOpen)}); err != nil {
		t.Fatal(err)
	}
	f.script.then(hold())
	if err := f.runs.Apply(old.ID, RunOp{Op: OpSubmit, Text: "Look again."}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { rv, _ := f.runs.Get(old.ID); return rv.Running })
	if _, err := f.tickets.Update(f.project, id, TicketPatch{Status: ptr(TicketReady)}); err != nil {
		t.Fatal(err)
	}
	_, err := f.tr.Start(context.Background(), f.project, id)
	if !errors.As(err, new(startingRefusal)) {
		t.Fatalf("Start = %v, want a starting refusal", err)
	}
	if rv, _ := f.runs.Get(old.ID); !rv.Live || !rv.Running {
		t.Fatal("the person's turn was ended")
	}
}

func TestAChildRepositoryWorktreeLeavesTheRootCheckoutClean(t *testing.T) {
	root := gitRepo(t, "main")
	child := filepath.Join(root, "child")
	runGit(t, root, "init", "-q", "-b", "main", child)
	runGit(t, child, "config", "user.name", "Test")
	runGit(t, child, "config", "user.email", "test@example.com")
	runGit(t, child, "config", "commit.gpgsign", "false")
	writeFile(t, child, "README.md", "child\n")
	runGit(t, child, "add", "-A")
	runGit(t, child, "commit", "-q", "-m", "first")
	writeFile(t, root, ".gitignore", "/child/\n")
	runGit(t, root, "add", "-A")
	runGit(t, root, "commit", "-q", "-m", "ignore child")

	f := newFixture(t, root)
	id := f.readyIn("child", "in the child")
	f.script.then(say("Stuck."))
	f.start(id)
	f.next(id, 0)
	if !pathExists(f.worktree(id)) {
		t.Fatal("the child ticket has no worktree")
	}
	if out := runGit(t, root, "status", "--porcelain", "--untracked-files=all"); out != "" {
		t.Errorf("the root checkout is dirty:\n%s", out)
	}
}

func TestDiscardRefusesAWorktreeWaitingForAMerge(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, gitRepo(t, "main"))
	writeFile(t, f.repo, "scratch.txt", "mine\n")
	id := f.ready("pending")
	f.script.then(edit(filepath.Join(f.worktree(id), "p.txt"), "p\n", done("Wrote p.")))
	v := f.start(id)
	f.next(id, 0)
	if err := f.tr.Stop(v.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.tickets.Get(f.project, id); got.Status != TicketBlocked || !got.MergePending {
		t.Fatalf("ticket = %s, mergePending %v", got.Status, got.MergePending)
	}
	refusal(t, f.tr.Discard(ctx, f.project, id), id+" is waiting for a merge")
	if !gitx.BranchExists(ctx, f.repo, "aigem/"+id) {
		t.Error("the branch was deleted")
	}
}

func TestTicketRunsOpenTheirRoleModel(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	f.script.then(hold())
	f.plan(f.openTicket("default"))
	f.roleModels = map[string]string{config.RolePlanner: "x/plan", config.RoleImplementer: "x/impl"}
	f.script.then(hold())
	f.plan(f.openTicket("goal"))
	f.script.then(hold())
	f.start(f.ready("work"))
	f.mu.Lock()
	defer f.mu.Unlock()
	if want := []string{"", "x/plan", "x/impl"}; !slices.Equal(f.asked, want) {
		t.Fatalf("runs asked for %q, want %q", f.asked, want)
	}
}

func TestATicketRunIsShownItsImages(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("look")
	png := []byte("\x89PNG\r\n\x1a\nxx")
	if _, err := f.tickets.AddAttachment(f.project, id, []NewAttachment{{Name: "shot.png", Data: png}}); err != nil {
		t.Fatal(err)
	}
	v := f.start(id)
	evs, err := f.runs.Events(v.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Kind == uisession.KindUserMessage {
			if ev.Images != 1 || !strings.Contains(ev.Text, "- shot.png (image/png, 10 bytes): shown to you") {
				t.Errorf("first message has %d images:\n%s", ev.Images, ev.Text)
			}
			return
		}
	}
	t.Fatal("the run was sent no message")
}

func TestASubticketRunReadsItsParentAndSiblings(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	goal, err := f.tickets.Create(f.project, NewTicket{Title: "goal", Body: "Make rows two lines."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.Comment(f.project, goal.ID, "aigem", "- TCK-2: layout\n- TCK-3: colour"); err != nil {
		t.Fatal(err)
	}
	var kids []string
	for _, title := range []string{"layout", "colour"} {
		k, err := f.tickets.Create(f.project, NewTicket{Title: title, Parent: goal.ID})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.tickets.Update(f.project, k.ID, TicketPatch{Status: ptr(TicketReady)}); err != nil {
			t.Fatal(err)
		}
		kids = append(kids, k.ID)
	}
	got := f.firstMessage(f.start(kids[0]).ID)
	for _, want := range []string{
		"## Part of TCK-1: goal", "Make rows two lines.", "aigem: - TCK-2: layout",
		"- TCK-2: layout (running), this ticket\n", "- TCK-3: colour (ready)\n", ticketRule,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the first message lacks %q:\n%s", want, got)
		}
	}
}

func TestARunsTemporaryDirectoryIsIgnoredInItsWorktree(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("x")
	f.start(id)
	out, err := exec.Command("git", "-C", f.worktree(id), "check-ignore", runTmp+"/debug.test.ts").CombinedOutput()
	if err != nil {
		t.Fatalf("%s is not ignored in the worktree: %s %v", runTmp, out, err)
	}
	if !strings.Contains(ticketRule, runTmp+"/") || !strings.Contains(ticketRule, "docker") {
		t.Errorf("the ticket rule does not name %s or docker", runTmp)
	}
}

func TestAnUnattendedRunIsRefusedADeletionInsteadOfWaitingForAPerson(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	shell := true
	if _, err := f.projects.SetDispatch(f.project, nil, nil, &shell); err != nil {
		t.Fatal(err)
	}
	id := f.ready("keep notes")
	f.script.then(call("bash", `{"cmd":"echo notes > notes.txt"}`), call("bash", `{"cmd":"rm -f notes.txt"}`),
		done("Kept notes."), say("Finished."))
	v := f.start(id)
	if got := f.next(id, 0); got.Status != TicketDone {
		t.Fatalf("ticket = %s %q", got.Status, lastComment(got))
	}
	evs, err := f.runs.Events(v.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	refused := false
	for _, ev := range evs {
		if ev.Kind == uisession.KindApprovalRequest {
			t.Fatalf("an unattended run asked a person: %+v", ev)
		}
		refused = refused || strings.Contains(ev.Text, "may not delete files")
	}
	if !refused {
		t.Error("the model was not told why rm was refused")
	}
	if _, err := os.Stat(filepath.Join(f.repo, "notes.txt")); err != nil {
		t.Errorf("the refused rm removed notes.txt: %v", err)
	}
}

func TestAnEmptyAnswerContinuesInsteadOfBlocking(t *testing.T) {
	f := newFixture(t, gitRepo(t, "main"))
	id := f.ready("quiet change")
	f.script.then(say(""), say(""))
	f.script.then(edit(filepath.Join(f.worktree(id), "q.txt"), "q\n", done("Finished.")), say("Done."))
	f.start(id)
	if got := f.next(id, 0); got.Status != TicketDone {
		t.Fatalf("ticket = %s %q", got.Status, lastComment(got))
	}
}
