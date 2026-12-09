package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gigovich/aigem/internal/llm"
	"github.com/gigovich/aigem/internal/session"
	"github.com/gigovich/aigem/internal/store"
	"github.com/gigovich/aigem/internal/tools"
	"github.com/gigovich/aigem/internal/uisession"
)

// The daemon's runs: the conversations it has open, the record it keeps of each
// one, and the operations a front-end performs on them.
//
// A run is one uisession.Local and one journal - the same conversation the
// terminal opens, reached over HTTP instead of over a keyboard. What this type
// adds is the table: an id a URL can name, a record that outlives the process,
// and a lifecycle the daemon can shut down as a whole.
//
// Building the session is deliberately not here. Choosing a model, opening a
// credential and loading an environment are the binary's job, and doing them
// here would put the whole of internal/llm and internal/auth behind every test
// of the table. Open is what a caller supplies instead.

var (
	// ErrNoRun is returned for an id the table does not hold.
	ErrNoRun = errors.New("runner: no such run")
	// ErrRunClosed is returned for an operation that needs the live session of a
	// run whose session is gone: it was closed, or it belongs to a daemon that
	// has since restarted. Its timeline is still readable from the journal.
	ErrRunClosed = errors.New("runner: this run is closed")
	// ErrRunsClosed is returned once the registry itself has been shut down.
	ErrRunsClosed = errors.New("runner: the run registry is closed")
	// ErrRunMode is returned for a mode this build does not open runs in.
	ErrRunMode = errors.New("runner: unsupported run mode")
	// ErrTooManyRuns is returned once the daemon is holding as many live
	// conversations as it will.
	ErrTooManyRuns = errors.New("runner: too many conversations are open")
	// ErrRunState is returned when a run exists but is not in the state the
	// operation needs: resuming one that is already live or already paused and
	// being resumed, pausing one that is not live, or deleting one that is
	// still live or mid-transition. It is distinct from ErrNoRun, which says
	// the id is not in the table at all, so a caller can tell "gone" from
	// "not now".
	ErrRunState = errors.New("runner: the run is not in the state this operation needs")
	// ErrNoBlob is returned when nothing was stored beside the journal for that
	// event: the result was short enough to be journalled whole, the event is
	// not a tool result at all, the run never had a turn and so has no journal
	// directory, or the write that would have kept the body failed - in which
	// case the event says so rather than promising one.
	ErrNoBlob = errors.New("runner: no stored body for that event")
)

// maxLiveRuns is how many conversations one daemon holds at once.
//
// A run is not cheap: a tools registry, a model handle, an event ring, and
// whatever the model's context holds. Nothing about the API stops a client
// looping on POST, and without a ceiling that loop is an out-of-memory with no
// backstop. The number is chosen the way the socket cap was - far past what a
// person opens and far short of what hurts - and a run that is closed gives its
// place back.
const maxLiveRuns = 32

// RunStatus is the durable state of a run. It is deliberately coarse: whether
// there is a session to talk to is what a client has to know before it opens a
// socket, and everything finer - running a turn, parked on an approval - is
// live state that no file can be right about.
type RunStatus string

const (
	// RunOpen means the session is live in this daemon.
	RunOpen RunStatus = "open"
	// RunPaused means a person paused the run: its session was stopped and its
	// context saved, but the run may be resumed under its own id. It is durable
	// and distinct from RunClosed, which is final - a paused run is a promise
	// that the conversation continues, and loading the table must never turn
	// one into the other.
	RunPaused RunStatus = "paused"
	// RunClosed means the record and its journal remain and the session is gone.
	RunClosed RunStatus = "closed"
	// RunRemoved is the status a deleted run is announced with, and the row
	// kept for the last id handed out so a restart never reuses it.
	RunRemoved RunStatus = "removed"
)

// Run is the durable half of a run: what survives a restart.
//
// SessionID is the id the journal is keyed by. It is stamped from the session
// the run was opened with, so a record has one from the start - but the journal
// itself is only written from the first turn, because a conversation opened and
// walked away from is not worth a file. Reading back a run that never had one
// is an empty timeline, not an error.
type Run struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionId,omitempty"`
	// ProjectID names the project the run works in. A record saved before every
	// run had a project has none, and can no longer be opened.
	ProjectID string `json:"projectId,omitempty"`
	// TicketID, Worktree and Branch are set on a run that works on a ticket.
	TicketID string    `json:"ticketId,omitempty"`
	Worktree string    `json:"worktree,omitempty"`
	Branch   string    `json:"branch,omitempty"`
	Mode     Mode      `json:"mode"`
	Title    string    `json:"title,omitempty"`
	Model    string    `json:"model,omitempty"`
	Root     string    `json:"root,omitempty"`
	Status   RunStatus `json:"status"`
	Created  time.Time `json:"created"`
	// Updated is when this record last changed - opened, renamed, switched
	// model, closed. It is not the last thing that happened in the
	// conversation: a turn does not rewrite the table.
	Updated time.Time `json:"updated"`
}

// RunView is a run as a reader gets it: the record, plus what only the live
// session knows and no file can be right about.
type RunView struct {
	Run
	// Live is whether a session is attached. A closed run answers reads from
	// its journal and refuses everything else.
	Live bool
	// Running is whether a turn is in flight.
	Running bool
	// Waiting is whether the turn is parked on an approval nobody has answered.
	Waiting bool
	// Step is whether the person is asked about every tool call. It is the
	// inverse of the session's auto mode, and it is reported this way round
	// because "step mode" is the toggle a front-end draws.
	Step bool
	// Seq is the last event sequence the session has emitted, so a client can
	// tell whether it is caught up without opening the stream.
	Seq uint64
}

// RunRequest is what a client asked for when it created a run. Everything in it
// is a preference: OpenRun resolves the model and the root, and reports what it
// actually built in Opened.
type RunRequest struct {
	// Mode is the session policy. The zero value is interactive.
	Mode Mode
	// Title names the conversation before its first turn does.
	Title string
	// Model is the reference to open, in the "provider/id" form the wire uses.
	// Empty takes the daemon's default.
	Model string
	// ProjectID selects the environment the run opens in. Open resolves it.
	ProjectID string
	// TicketID, Worktree and Branch tie an autonomous run to a ticket. Open roots the
	// session's tools at Worktree.
	TicketID, Worktree, Branch string
	// Dir roots a run that has no worktree, such as a planner at a repository's main checkout.
	Dir string
	// Profile names the capability profile of an autonomous run; empty is the default.
	Profile string
	// Tools are registered into the session once it is built, past the mode's tool subset.
	Tools []tools.Tool
	// OnTurn is called with every turn_start and turn_end, in order, on a
	// goroutine of the run's own; a slow call delays only the next one.
	OnTurn func(uisession.Event)
}

// Root is where the session's tools are rooted: the ticket's worktree, else Dir, else dir.
func (req RunRequest) Root(dir string) string {
	switch {
	case req.Worktree != "":
		return req.Worktree
	case req.Dir != "":
		return req.Dir
	}
	return dir
}

// readOnlyProfile is the capability profile a run without a worktree must have; shellProfile is the
// one that adds bash.
const (
	readOnlyProfile = "read-only"
	shellProfile    = "shell"
)

// allowed says whether the request's mode, profile and root go together. The autonomous policy
// approves edits on the assumption that a ticket's worktree is all the session can reach; a run
// without one may only read. A ticket's run in a worktree may also have bash.
func (req RunRequest) allowed() bool {
	switch req.Mode {
	case ModeInteractive:
		return req.Profile == ""
	case ModeAutonomous:
		return req.TicketID != "" && ((req.Profile == "" || req.Profile == shellProfile) && req.Worktree != "" ||
			req.Profile == readOnlyProfile && (req.Worktree != "" || req.Dir != ""))
	}
	return false
}

// Opened is what OpenRun built. It is reported rather than assumed, because
// the model a run got is the one the registry could open and not the one the
// request named.
type Opened struct {
	Model string
	Root  string
	// There is deliberately no Title. A conversation's name belongs to the
	// conversation - a SessionStart hook may set it, the first message
	// otherwise does - and a second place to put one would only ever be the
	// same string read from the same session, or a disagreement with nothing to
	// settle it.
	// Release is called once the session has been saved and closed, for
	// whatever the caller allocated alongside it - an environment reference, a
	// worktree. It may be nil, and it is called exactly once per run.
	Release func()
}

// OpenRun builds the session behind a new run.
//
// It runs without the registry's lock held: it dials MCP servers and executes
// the SessionStart hook, either of which can take tens of seconds, and a table
// that could not be read while one run was starting would be a daemon that
// stops answering because somebody opened a chat.
type OpenRun func(ctx context.Context, req RunRequest) (*Session, Opened, error)

// RunsConfig configures a registry.
type RunsConfig struct {
	// Open builds the session behind a new run. It is required.
	Open OpenRun
	// Store persists the table. A nil store keeps the runs in memory alone,
	// which is what a daemon with nowhere to write falls back to: the table
	// still works, it just does not survive the process. Whether a conversation
	// can be opened at all in that state is Open's answer, not this one.
	Store *store.File[[]Run]
	// Notify is called with a run whose record has changed - opened, named by
	// its conversation, switched model, closed.
	//
	// It exists because most of those do not happen during an HTTP request. A
	// run gets its name on the first message, which arrives up a websocket, and
	// a daemon that only announced what its own routes did would leave every
	// other tab showing an untitled run until something else moved.
	//
	// It is called without the registry's lock, and must not block: whatever is
	// on the other end is a fan-out to connected pages, and a slow one would
	// hold up the conversation that caused it.
	Notify func(RunView)
	// Now is the clock, so a test can pin the timestamps it asserts on.
	Now func() time.Time
}

// Runs is the daemon's table of conversations.
type Runs struct {
	open   OpenRun
	notify func(RunView)
	now    func() time.Time

	// once makes Close idempotent, and makes a second caller wait for the first
	// rather than return while the conversations are still being saved.
	once sync.Once
	// opening counts the Creates that are past the closed check and still
	// building a session, and the Removes still deleting a run's files. Close
	// waits on it, because a session built after the shutdown has walked the
	// table would otherwise be saved and closed after the daemon has torn down
	// the environment its SessionEnd hook runs in.
	opening sync.WaitGroup

	mu   sync.Mutex
	file *store.File[[]Run]
	// byID and order are the table: the map answers a lookup, and the slice
	// keeps the order runs were created in, which is the order a list is served
	// in and the one a client sees as stable.
	byID  map[string]*liveRun
	order []string
	// next is the highest run number handed out. It survives a restart through
	// the table, so a restarted daemon does not reuse an id its journal still
	// holds a timeline for.
	next int
	// pending counts the Creates and Resumes that are building a session and
	// have no live row yet. Without it the ceiling below counts only what has
	// finished arriving, and a client issuing its POSTs in parallel walks
	// straight past it - the window being exactly the MCP dial and the
	// SessionStart hook.
	pending int
	closed  bool
}

// row is a record and its session, read together under the lock and used after
// it: everything about the live half takes the session's own mutex.
type row struct {
	rec  Run
	sess *Session
}

// liveRun is one row: the record, and the session while there is one.
type liveRun struct {
	rec  Run
	sess *Session
	// release is Opened.Release, cleared as it is called so that closing a run
	// twice does not release its environment twice.
	release func()
	// closing is the session Stop has detached and is still closing, so a Remove landing
	// meanwhile can discard it.
	closing *Session
	// resuming marks a row whose session Resume is building outside the lock:
	// the row is paused and holds no session, yet a resume is on its way, so
	// operations that would move the row meanwhile are refused and a forced
	// removal leaves the builder to find its row gone and close what it built.
	resuming bool
	// version counts the changes to this row. It exists so that a view built
	// outside the lock - which is the only way to build one, since it asks the
	// session questions - can be discarded when the row moved while it was
	// being built. See publish.
	version uint64
}

// NewRuns loads the table and returns the registry.
//
// Runs that were open belonged to a daemon that is gone: their sessions did not
// survive the process, and leaving them marked open would offer a client a
// socket onto nothing. They are brought to closed here, and the correction is
// written back, so a daemon that starts and dies again does not have to make it
// a second time. Paused runs are the exception: a pause carries no session to
// lose, so it is kept as it was and stays resumable under its own id.
func NewRuns(cfg RunsConfig) (*Runs, error) {
	if cfg.Open == nil {
		return nil, errors.New("runner: a run registry needs a way to open a session")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	notify := cfg.Notify
	if notify == nil {
		notify = func(RunView) {}
	}
	r := &Runs{
		open: cfg.Open, notify: notify, now: now,
		file: cfg.Store, byID: map[string]*liveRun{},
	}
	if cfg.Store == nil {
		return r, nil
	}
	saved, err := cfg.Store.Load()
	if err != nil {
		return nil, fmt.Errorf("runner: could not read the run table: %w", err)
	}
	stale := false
	for _, rec := range saved {
		if rec.ID == "" || r.byID[rec.ID] != nil {
			// A duplicate id would make one of the two rows unreachable, and a
			// row with no id is unreachable already. Dropping it is a correction
			// the next save records.
			stale = true
			continue
		}
		if n := runNumber(rec.ID); n > r.next {
			r.next = n
		}
		if rec.Status == RunRemoved {
			continue
		}
		// Open means the session went with the process that held it; an unknown
		// status is corrected the same way. Paused is left alone: it claims no
		// session, and turning it into closed would take away the resume the
		// pause was a promise of.
		if rec.Status != RunClosed && rec.Status != RunPaused {
			rec.Status = RunClosed
			rec.Updated = now()
			stale = true
		}
		r.byID[rec.ID] = &liveRun{rec: rec}
		r.order = append(r.order, rec.ID)
	}
	if stale {
		r.mu.Lock()
		r.saveLocked()
		r.mu.Unlock()
	}
	return r, nil
}

// runNumber reads the counter back out of an id. An id this daemon did not
// mint - a table edited by hand, a format from another version - counts as
// zero, so it never lowers the next one.
func runNumber(id string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(id, runIDPrefix))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

const runIDPrefix = "RUN-"

// Create opens a run.
//
// The id is reserved before the session is built and is not returned to the
// pool if building fails: two runs must never be handed the same id, and an id
// is cheap.
func (r *Runs) Create(ctx context.Context, req RunRequest) (RunView, error) {
	if req.Mode == "" {
		req.Mode = ModeInteractive
	}
	if !req.allowed() {
		return RunView{}, fmt.Errorf("%w: %q with profile %q", ErrRunMode, req.Mode, req.Profile)
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return RunView{}, ErrRunsClosed
	}
	if n := r.liveLocked() + r.pending; n >= maxLiveRuns {
		r.mu.Unlock()
		return RunView{}, fmt.Errorf("%w: %d are open, and %d is the limit; delete one first",
			ErrTooManyRuns, n, maxLiveRuns)
	}
	r.next++
	id := runIDPrefix + strconv.Itoa(r.next)
	// Both registered under the lock, next to the check they belong to: Close
	// sets closed under this lock and then waits, so nothing can join after the
	// wait has started, and the ceiling counts this run from the moment it is
	// allowed rather than from the moment it finishes.
	r.pending++
	r.opening.Add(1)
	r.mu.Unlock()
	// counted is cleared in the same critical section that adds the row, so the
	// two halves of the count never both hold this run. Doing it in a lock of
	// its own - which is what the deferred release does when the run never
	// arrives - let live+pending exceed the ceiling for as long as it took to
	// build a view and rewrite the table, and refused creates while slots were
	// free.
	counted := true
	uncount := func() {
		if counted {
			counted = false
			r.pending--
		}
	}
	defer func() {
		r.mu.Lock()
		uncount()
		r.mu.Unlock()
		r.opening.Done()
	}()

	sess, opened, err := r.open(ctx, req)
	if err != nil {
		// Whatever it allocated before failing is still the caller's to give
		// back. Today's Open returns a zero Opened on every error, but Release
		// is documented as called once per run and this path is the one that
		// would call it never.
		release(opened.Release)
		return RunView{}, err
	}
	if sess == nil || sess.Local == nil {
		release(opened.Release)
		return RunView{}, errors.New("runner: the run was opened without a session")
	}
	for _, t := range req.Tools {
		sess.Tools.Register(t)
	}

	meta := sess.Local.Meta()

	r.mu.Lock()
	// Stamped under the lock, so the order runs were created in and the order
	// their timestamps read are the same one. Read before it, two runs opened
	// at once could be listed in an order their Created fields contradict.
	now := r.now()
	rec := Run{
		ID: id, SessionID: meta.ID, ProjectID: req.ProjectID, Mode: req.Mode,
		TicketID: req.TicketID, Worktree: req.Worktree, Branch: req.Branch,
		Title: meta.Title, Model: opened.Model, Root: opened.Root,
		Status: RunOpen, Created: now, Updated: now,
	}
	if r.closed {
		// The registry shut down while the session was starting. It is not in
		// the table, so nothing else will ever close it.
		r.mu.Unlock()
		closeSession(sess, opened.Release)
		return RunView{}, ErrRunsClosed
	}
	lr := &liveRun{rec: rec, sess: sess, release: opened.Release}
	r.byID[id] = lr
	r.order = append(r.order, id)
	// The row is the count now.
	uncount()
	r.saveLocked()
	r.mu.Unlock()

	r.watch(id, sess)
	if req.OnTurn != nil {
		follow(sess, req.OnTurn)
	}
	v := view(rec, sess)
	r.notify(v)
	return v, nil
}

// watch announces the run whenever the session's own state changes what a
// record says about it.
//
// Running, Waiting and Step are read off the live session by view(), so they
// are only ever as fresh as the last thing that happened to announce a record -
// and until this, that was opening, naming, switching a model and closing. A
// page listing runs showed every conversation as running from its first message
// until it was closed, and a status bar counting them said the same.
//
// It watches rather than subscribing: a subscriber is a client, and a registry
// keeping its own table honest has no business appearing on the presence list
// the other tabs are shown. The channel is closed when the session is, which is
// what ends this goroutine.
//
// What arrives is a wake-up rather than an event, so nothing can be missed: the
// announcement reads the run as it is at that moment, and a second wake-up
// while one is pending would say the same thing.
func (r *Runs) watch(id string, sess *Session) {
	moved, stop, err := sess.Local.Watch(
		uisession.KindTurnStart, uisession.KindTurnEnd,
		uisession.KindApprovalRequest, uisession.KindApprovalResolved)
	if err != nil {
		return
	}
	go func() {
		defer stop()
		for range moved {
			r.announce(id)
		}
	}()
}

// follow hands fn every turn_start and turn_end of the session, in order. It
// replays from the last event it handed over, so a wake-up that arrives while fn is busy loses
// nothing.
func follow(sess *Session, fn func(uisession.Event)) {
	seen := sess.Local.Seq()
	woke, stop, err := sess.Local.Watch(uisession.KindTurnStart, uisession.KindTurnEnd)
	if err != nil {
		slog.Warn("a run's turns cannot be followed", "err", err)
		return
	}
	go func() {
		defer stop()
		for range woke {
			evs, err := sess.Local.Replay(seen)
			running := false
			if err != nil {
				slog.Warn("a run's turns could not be read back", "err", err)
				// A turn's end and running=false land together, so the Seq read after a
				// false Running is past that end, and mid-turn seen stays for the next read.
				if running = sess.Local.Running(); !running {
					seen = sess.Local.Seq()
				}
			} else if n := len(evs); n > 0 {
				seen = evs[n-1].Seq
			}
			for _, ev := range turnEvents(evs, err, running) {
				fn(ev)
			}
		}
	}()
}

// turnEvents picks the turn events out of a replay. A replay that failed while no turn is
// running stands for the turn_end it may have lost, so a caller waiting on one is not left
// waiting; mid-turn, the next wake-up reads the end.
func turnEvents(evs []uisession.Event, err error, running bool) []uisession.Event {
	if err != nil {
		if running {
			return nil
		}
		return []uisession.Event{{Kind: uisession.KindTurnEnd,
			Error: "the run's events could not be read back: " + err.Error()}}
	}
	var out []uisession.Event
	for _, ev := range evs {
		switch ev.Kind {
		case uisession.KindTurnStart, uisession.KindTurnEnd:
			out = append(out, ev)
		}
	}
	return out
}

// List reports every run, oldest first.
func (r *Runs) List() []RunView {
	r.mu.Lock()
	rows := make([]row, 0, len(r.order))
	for _, id := range r.order {
		if lr := r.byID[id]; lr != nil {
			rows = append(rows, row{lr.rec, lr.sess})
		}
	}
	r.mu.Unlock()

	// Outside the lock: every live field below takes the session's own lock,
	// and holding the table's across them would let one busy conversation stall
	// a list of all the others.
	out := make([]RunView, 0, len(rows))
	for _, r := range rows {
		out = append(out, view(r.rec, r.sess))
	}
	return out
}

// Get reports one run.
func (r *Runs) Get(id string) (RunView, error) {
	rec, sess, err := r.row(id)
	if err != nil {
		return RunView{}, err
	}
	return view(rec, sess), nil
}

// Events returns the run's timeline after since, at most limit events.
//
// A live run replays from the session, which falls back to the journal for
// anything the ring no longer holds; a closed one reads the journal directly. A
// gap the journal cannot fill is uisession.ErrTruncated, which a client answers
// by reloading rather than by rendering a hole.
func (r *Runs) Events(id string, since uint64, limit int) ([]uisession.Event, error) {
	rec, sess, err := r.row(id)
	if err != nil {
		return nil, err
	}
	var evs []uisession.Event
	switch {
	case sess != nil:
		evs, err = sess.Local.Replay(since)
	case rec.SessionID != "":
		// The sess == nil arm, so there is no live id to prefer: the record is
		// what sessionID would return.
		evs, err = uisession.ReadJournal(rec.SessionID, since)
		if errors.Is(err, fs.ErrNotExist) {
			// The record outlived its journal - a state directory cleared, a
			// conversation that ended before its first turn was written. An
			// empty timeline is the truth about it.
			evs, err = nil, nil
		}
	}
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(evs) > limit {
		evs = evs[:limit]
	}
	return evs, nil
}

// Blob returns the whole body of a tool result whose journalled form was
// trimmed, for the event at seq.
//
// It reads the journal's sidecar rather than the session, so a closed run and a
// run whose daemon has since restarted answer it too - which is the point: what
// a timeline shows for an oversized result is its head, and the whole of it is
// only ever on disk. An event that carries no stored body is ErrNoBlob, and a
// client that asked for one it was not promised gets the same answer as one
// that asked for a seq that never existed.
func (r *Runs) Blob(id string, seq uint64) (string, error) {
	rec, sess, err := r.row(id)
	if err != nil {
		return "", err
	}
	var m session.Meta
	if sess != nil && sess.Local != nil {
		m = sess.Local.Meta()
	}
	sid := sessionID(rec, m)
	if sid == "" {
		return "", ErrNoBlob
	}
	body, err := uisession.ReadBlob(sid, seq)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNoBlob
	}
	if err != nil {
		return "", err
	}
	return body, nil
}

// Subscribe attaches a client to a live run and returns its event channel plus
// a function to detach. since is the last sequence the client already has.
func (r *Runs) Subscribe(id string, c uisession.Client, since uint64) (
	<-chan uisession.Event, func(), error,
) {
	_, sess, err := r.row(id)
	if err != nil {
		return nil, nil, err
	}
	if sess == nil {
		return nil, nil, ErrRunClosed
	}
	return sess.Local.Subscribe(c, since)
}

// Artifacts reports the files the run changed, with the content before and
// after.
func (r *Runs) Artifacts(id string) (map[string]tools.FileChange, error) {
	rec, sess, err := r.row(id)
	if err != nil {
		return nil, err
	}
	if sess != nil {
		return sess.Local.Artifacts(), nil
	}
	// The session is gone; what it changed was written beside its journal on
	// every save. A run that never had a turn has no journal and changed nothing.
	if rec.SessionID == "" {
		return map[string]tools.FileChange{}, nil
	}
	arts, err := uisession.ReadArtifacts(rec.SessionID)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]tools.FileChange{}, nil
	}
	return arts, err
}

// RunOp is one operation a client performs on a run. Which fields apply is
// determined by Op.
type RunOp struct {
	Op string
	// Text and Images are a submitted message.
	Text   string
	Images []llm.Image
	// ID and Decision answer an approval; By labels who answered, so the other
	// attached clients can show who decided instead of reporting a failure.
	ID       string
	Decision uisession.Decision
	By       string
	// Name and Args are a slash command and its argument line.
	Name string
	Args string
	// On is step mode: with it on, the person is asked about every tool call.
	// It is the inverse of the session's auto mode, and it is expressed this
	// way round because "step mode" is the toggle a person sees.
	On bool
	// Ref is a model reference for switch_model, and Persist saves it as the
	// preference for the next session too.
	Ref     string
	Persist bool
}

// The operations a run takes. They are named here rather than being an open
// string so that a front-end's typo is a refusal with a list, and so that the
// set a transport advertises is the set this file implements.
const (
	OpSubmit      = "submit"
	OpInterrupt   = "interrupt"
	OpResolve     = "resolve"
	OpCommand     = "command"
	OpStepMode    = "step_mode"
	OpSwitchModel = "switch_model"
)

// Apply carries out one operation on a live run.
//
// Everything it can refuse is a client mistake rather than a fault: an approval
// somebody else answered first, a command that does not exist, a model that
// cannot be opened. The caller reports them to the client that asked, and the
// conversation goes on.
func (r *Runs) Apply(id string, op RunOp) error {
	_, sess, err := r.row(id)
	if err != nil {
		return err
	}
	if sess == nil {
		return ErrRunClosed
	}
	l := sess.Local
	switch op.Op {
	case OpSubmit:
		if err := l.Submit(op.Text, op.Images); err != nil {
			return err
		}
		// The first message is where a conversation gets its id and its name.
		r.sync(id, sess)
		return nil
	case OpInterrupt:
		l.Interrupt()
		return nil
	case OpResolve:
		return l.Resolve(op.ID, op.Decision, op.By)
	case OpCommand:
		return l.Command(op.Name, op.Args)
	case OpStepMode:
		l.SetAutoMode(!op.On)
		// Announced, because it changes what a record says: Step is read off
		// the live session in view(). Without this the client that asked has
		// nothing to read back - the answer to an applied operation is silence
		// - and a page that re-fetched the record instead would be racing this
		// very call, since the operation arrives on the socket and the fetch
		// goes over HTTP.
		r.announce(id)
		return nil
	case OpSwitchModel:
		// Refused while a turn is in flight. The switch itself reads the
		// agent's messages to re-estimate the context window, and the turn
		// goroutine is writing them - a data race in internal/agent that this
		// is the daemon's reachable path to. It is also the answer that makes
		// sense on its own: the turn already started against the model being
		// replaced, so switching under it changes nothing about the answer
		// being produced.
		if l.Running() {
			return uisession.ErrBusy
		}
		info, err := l.SwitchModel(op.Ref, op.Persist)
		if err != nil {
			return err
		}
		r.setModel(id, info.Ref())
		return nil
	default:
		return fmt.Errorf("runner: unknown run operation %q", op.Op)
	}
}

// announce publishes a run's current record. It is for a change that alters
// what a record reports without altering the record itself - the live
// session's own state, which view() reads.
func (r *Runs) announce(id string) { r.publish(id) }

// publish builds a run's view and sends it, unless the row moved while it was
// being built.
//
// The window is wide and the consequence is severe. view() asks the session
// five questions, each taking the session's own mutex, and none of that can be
// done under this registry's lock - the two are deliberately never held
// together. A Remove landing in the middle would otherwise publish the closed
// record first and this stale one after, so the last thing every tab is told
// about a conversation that has ended is that it is open, live and running -
// and `live` is the field a client reads before it decides whether to keep
// dialling.
//
// The row's version is what closes it: a change that moved the row published
// its own view, and this one is then not worth sending. Dropping it is safe in
// a way that sending it is not, because the newer one is strictly more true.
// betweenBuildAndPublish is a seam for the test that proves the check below is
// load-bearing. It is nil in every build but the test binary's.
var betweenBuildAndPublish func()

func (r *Runs) publish(id string) {
	r.mu.Lock()
	lr := r.byID[id]
	if lr == nil {
		r.mu.Unlock()
		return
	}
	rec, sess, version := lr.rec, lr.sess, lr.version
	r.mu.Unlock()

	v := view(rec, sess)
	// The window this exists to close, made reachable: building the view above
	// asks the session five questions and cannot hold the registry's lock, so
	// a close can land here. Nothing sets this outside the test binary.
	if betweenBuildAndPublish != nil {
		betweenBuildAndPublish()
	}

	r.mu.Lock()
	stale := r.byID[id] != lr || lr.version != version
	r.mu.Unlock()
	if stale {
		return
	}
	r.notify(v)
}

// setModel records the model a run switched to. The switch has already
// happened, so a record that cannot be written is a stale row rather than a
// failed operation, and reporting it to the client that asked would say the
// switch did not happen.
func (r *Runs) setModel(id, ref string) {
	r.mu.Lock()
	lr := r.byID[id]
	if lr == nil || lr.rec.Model == ref {
		r.mu.Unlock()
		return
	}
	lr.rec.Model = ref
	lr.rec.Updated = r.now()
	lr.version++
	r.saveLocked()
	r.mu.Unlock()

	r.publish(id)
}

// Remove deletes a run: the session is ended, the row leaves the table, and the
// journal and the saved conversation are deleted from disk.
//
// The row goes in one critical section, so a second caller gets ErrNoRun and
// every other reader finds the run gone. A table that cannot be written leaves
// the run in place and returns the error, so the delete can be retried rather
// than coming back after a restart. The session is discarded, so no later save
// writes the conversation back, and the files go after it. A file that cannot
// be deleted is logged: the run is already gone from every list.
//
// Remove is the forced path the rollback flows use: it discards a live session
// on purpose. The user-facing removal is RemoveInactive, which refuses a run
// that is still live or mid-transition.
func (r *Runs) Remove(id string) error { return r.erase(id, false) }

// RemoveInactive deletes a run that is not live and not mid-transition: the
// user-facing removal, for the person working through a list of runs. A run
// that still holds a session, one a Stop or Pause is closing, or one a Resume
// is building is refused with ErrRunState and nothing about it is touched -
// the caller retries once the run has settled. That refusal is the point: the
// pause button and the delete button belong to different states of a run, and
// a stale tab pressing delete on a running run gets a conflict rather than a
// discarded conversation.
func (r *Runs) RemoveInactive(id string) error { return r.erase(id, true) }

func (r *Runs) erase(id string, inactiveOnly bool) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return ErrRunsClosed
	}
	lr := r.byID[id]
	if lr == nil {
		r.mu.Unlock()
		return ErrNoRun
	}
	if inactiveOnly && (lr.sess != nil || lr.closing != nil || lr.resuming) {
		// Live, being closed, or being resumed: changing state, so the delete
		// refuses without side effects rather than racing the move.
		r.mu.Unlock()
		return fmt.Errorf("%w: run %s is live or changing state", ErrRunState, id)
	}
	order := r.order
	delete(r.byID, id)
	r.order = slices.DeleteFunc(slices.Clone(order), func(o string) bool { return o == id })
	if err := r.writeLocked(); err != nil {
		r.byID[id], r.order = lr, order
		r.mu.Unlock()
		return err
	}
	// Counted with the Creates, so a shutdown waits for these files to go
	// rather than letting the process exit with them half deleted.
	r.opening.Add(1)
	defer r.opening.Done()
	sess, rel := lr.sess, lr.release
	if sess == nil {
		// Stop is closing it; discarding it keeps that close's save from writing the files back.
		sess = lr.closing
	}
	lr.sess, lr.release = nil, nil
	rec := lr.rec
	rec.Status = RunRemoved
	rec.Updated = r.now()
	r.mu.Unlock()

	var meta session.Meta
	if sess != nil && sess.Local != nil {
		sess.Local.Discard()
		meta = sess.Local.Meta()
	}
	release(rel)
	r.notify(view(rec, nil))

	if sid := sessionID(rec, meta); sid != "" {
		if err := uisession.RemoveJournal(sid); err != nil {
			slog.Error("a deleted run's journal could not be removed", "run", id, "err", err)
		}
		if err := session.Remove(sid); err != nil {
			slog.Error("a deleted run's conversation could not be removed", "run", id, "err", err)
		}
	}
	return nil
}

// betweenDetachAndClose is a seam for the test that lands a Remove while Stop closes a session.
// It is nil in every build but the test binary's.
var betweenDetachAndClose func()

// Stop ends a run's session the way a daemon restart would: the turn is interrupted, the
// conversation saved, and the record and its journal stay.
func (r *Runs) Stop(id string) error {
	return r.endSession(id, RunClosed)
}

// Pause stops a live run and keeps it resumable: the turn in flight is
// interrupted, the conversation is saved, and the record is marked paused
// rather than closed, so Resume can bring the same run back under its own id.
//
// Pausing something that is not live is a state conflict (ErrRunState), not a
// missing id: a closed run is final, and a paused run is already paused.
func (r *Runs) Pause(id string) error {
	return r.endSession(id, RunPaused)
}

// endSession stops a run's session the way Stop and Pause share: the row is
// detached under the lock, the session is closed outside it - which interrupts
// the turn in flight and saves the conversation - and the record is then
// marked with the given final status. What the two differ in is only that
// status: RunClosed ends the run, RunPaused keeps it resumable.
func (r *Runs) endSession(id string, final RunStatus) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return ErrRunsClosed
	}
	lr := r.byID[id]
	switch {
	case lr == nil:
		r.mu.Unlock()
		return ErrNoRun
	case lr.sess == nil:
		if final == RunPaused {
			r.mu.Unlock()
			// Not live: already paused, or closed and final. Either way there
			// is no session to stop, and pausing one is a conflict rather than
			// a silent no-op.
			return ErrRunState
		}
		if lr.rec.Status == RunPaused {
			// A paused run asked to stop for good: the promise that the
			// conversation continues is over. There is no session to close -
			// the pause already saved and detached it - so the record turns
			// closed here, and a Resume then refuses it as final.
			lr.rec.Status = RunClosed
			lr.rec.Updated = r.now()
			lr.version++
			r.saveLocked()
			rec := lr.rec
			r.mu.Unlock()
			r.notify(view(rec, nil))
			return nil
		}
		r.mu.Unlock()
		return ErrRunClosed
	}
	r.opening.Add(1)
	defer r.opening.Done()
	sess, rel := lr.sess, lr.release
	lr.sess, lr.release, lr.closing = nil, nil, sess
	r.mu.Unlock()

	if betweenDetachAndClose != nil {
		betweenDetachAndClose()
	}
	meta := sess.Local.Meta()
	closeSession(sess, rel)

	r.mu.Lock()
	lr.closing = nil
	if r.byID[id] != lr {
		// Removed while the session was closing; Remove discarded it and announced it.
		r.mu.Unlock()
		return nil
	}
	if final == RunPaused {
		r.markPausedLocked(lr, meta)
	} else {
		r.markClosedLocked(lr, meta)
	}
	lr.version++
	r.saveLocked()
	rec := lr.rec
	r.mu.Unlock()
	r.notify(view(rec, nil))
	return nil
}

// Resume brings a paused run back under its own id: the same run record, the
// same conversation with its history, the same model and root, and a journal
// whose event sequence continues where the pause left it. The request supplies
// what only the caller knows - the tools to register and the turn handler -
// and what the record does not keep (the capability profile). The original
// prompt is not resent: resuming restores the conversation, and the next
// message is the client's to send.
//
// Resuming anything but a paused run is a state conflict (ErrRunState); a
// closed run is final. A resume that cannot rebuild its session - the open
// fails, or the saved conversation will not load - leaves the record paused
// and returns the error, with nothing held open in the meantime.
func (r *Runs) Resume(ctx context.Context, id string, req RunRequest) (RunView, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return RunView{}, ErrRunsClosed
	}
	lr := r.byID[id]
	switch {
	case lr == nil:
		r.mu.Unlock()
		return RunView{}, ErrNoRun
	case lr.sess != nil:
		// Already live; there is nothing to resume into.
		r.mu.Unlock()
		return RunView{}, fmt.Errorf("%w: run %s is live", ErrRunState, id)
	case lr.rec.Status != RunPaused:
		r.mu.Unlock()
		return RunView{}, fmt.Errorf("%w: run %s is %s, not paused", ErrRunState, id, lr.rec.Status)
	case lr.resuming:
		// A resume is already building this run's session; a second one would
		// build two and leave one of them attached to nothing.
		r.mu.Unlock()
		return RunView{}, fmt.Errorf("%w: run %s is already being resumed", ErrRunState, id)
	}
	// The ceiling counts what a resume will hold while it builds, exactly as
	// Create's reservation does, so a resume cannot slip one past the limit.
	if n := r.liveLocked() + r.pending; n >= maxLiveRuns {
		r.mu.Unlock()
		return RunView{}, fmt.Errorf("%w: %d are open, and %d is the limit; delete one first",
			ErrTooManyRuns, n, maxLiveRuns)
	}
	rec := lr.rec
	// The record is the run's identity: mode, project, ticket, worktree, model
	// and root are what it was opened with, and a resume comes back as itself.
	// The request carries what the record does not keep - the capability
	// profile. The tools and the turn handler are wired below, as Create's are.
	open := RunRequest{
		Mode:      rec.Mode,
		Title:     rec.Title,
		Profile:   req.Profile,
		ProjectID: rec.ProjectID,
		TicketID:  rec.TicketID,
		Worktree:  rec.Worktree,
		Branch:    rec.Branch,
		Model:     rec.Model,
	}
	if rec.Worktree == "" && rec.Root != "" {
		open.Dir = rec.Root
	}
	if !open.allowed() {
		r.mu.Unlock()
		return RunView{}, fmt.Errorf("%w: %q with profile %q", ErrRunMode, open.Mode, open.Profile)
	}
	lr.resuming = true
	r.pending++
	r.opening.Add(1)
	r.mu.Unlock()

	counted := true
	uncount := func() {
		if counted {
			counted = false
			r.pending--
		}
	}
	defer func() {
		r.mu.Lock()
		uncount()
		if r.byID[id] == lr {
			lr.resuming = false
		}
		r.mu.Unlock()
		r.opening.Done()
	}()

	sess, opened, err := r.open(ctx, open)
	if err != nil {
		release(opened.Release)
		return RunView{}, err
	}
	if sess == nil || sess.Local == nil {
		release(opened.Release)
		return RunView{}, errors.New("runner: the run was opened without a session")
	}
	// The row is checked before the conversation is restored: a removal that
	// landed while the session was built has already deleted the saved
	// conversation, so restoring first would report a failed read of a file
	// that is gone on purpose rather than the run being gone.
	r.mu.Lock()
	rowGone := r.closed || r.byID[id] != lr
	r.mu.Unlock()
	if rowGone {
		discardSession(sess, opened.Release)
		if r.closed {
			return RunView{}, ErrRunsClosed
		}
		return RunView{}, ErrNoRun
	}
	// The conversation the pause saved is restored into the new session: its
	// messages, its id, and its journal, whose event sequence continues from
	// where it stopped rather than starting over. A run that never had a turn
	// has no conversation to restore.
	if rec.SessionID != "" {
		if _, err := sess.Local.Load(rec.SessionID); err != nil {
			discardSession(sess, opened.Release)
			// A removal deletes the saved conversation, so a restore that
			// cannot read it may be the row going away rather than a fault of
			// its own: the row is checked again to say which it was.
			r.mu.Lock()
			closed, gone := r.closed, r.byID[id] != lr
			r.mu.Unlock()
			if gone {
				if closed {
					return RunView{}, ErrRunsClosed
				}
				return RunView{}, ErrNoRun
			}
			return RunView{}, fmt.Errorf("runner: could not restore the conversation of run %s: %w", id, err)
		}
	}
	for _, t := range req.Tools {
		sess.Tools.Register(t)
	}
	// Meta outside the registry lock: it takes the session's own mutex, which
	// a journal read or write holds for as long as the disk takes, as Close
	// does it.
	meta := sess.Local.Meta()

	r.mu.Lock()
	switch {
	case r.closed:
		r.mu.Unlock()
		discardSession(sess, opened.Release)
		return RunView{}, ErrRunsClosed
	case r.byID[id] != lr:
		// Removed while the session was being built; there is nothing to attach
		// it to, and what was built is closed rather than leaked.
		r.mu.Unlock()
		discardSession(sess, opened.Release)
		return RunView{}, ErrNoRun
	}
	lr.sess, lr.release = sess, opened.Release
	lr.rec.Status = RunOpen
	if lr.rec.SessionID == "" {
		// A run the table came without a conversation for keeps the one the
		// session was built with, so its journal has a name to be read under.
		lr.rec.SessionID = meta.ID
	}
	lr.rec.Updated = r.now()
	lr.version++
	// The row is the count now, as it is in Create: the session it holds is
	// what the ceiling measures from here on.
	uncount()
	lr.resuming = false
	r.saveLocked()
	rec = lr.rec
	r.mu.Unlock()

	r.watch(id, sess)
	if req.OnTurn != nil {
		follow(sess, req.OnTurn)
	}
	v := view(rec, sess)
	r.notify(v)
	return v, nil
}

// Close shuts the registry down: every live session is saved and closed, and
// the table records that none of them survived.
//
// Calling it twice is safe. It is what a daemon's shutdown calls, and it blocks
// until the sessions have finished unwinding, so a caller that returns from
// here can say the conversations are saved rather than that they were asked to
// save.
func (r *Runs) Close() { r.once.Do(r.shutdown) }

func (r *Runs) shutdown() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()

	// A Create that is past the check above is still building a session, and
	// will find the registry closed and close what it built. Waiting for it
	// here is what makes this function's promise true: without it that session
	// is saved and its SessionEnd hook run after the caller has gone on to tear
	// down the environment the hook needs - and after the process is free to
	// exit in the middle of the save.
	//
	// Bounded, because what it waits on is somebody else's code: Open dials a
	// provider and may refresh a credential over the network, and a Ctrl-C must
	// not be able to hang on a server that has stopped answering. Past the
	// bound the shutdown goes on and says so, which is the same trade
	// uisession.Close makes with a turn that will not unwind.
	if !waitFor(&r.opening, openWait) {
		slog.Warn("a run was still being opened when the daemon stopped waiting for it",
			"after", openWait)
	}

	r.mu.Lock()
	rows := make([]*liveRun, 0, len(r.order))
	for _, id := range r.order {
		if lr := r.byID[id]; lr != nil && lr.sess != nil {
			rows = append(rows, lr)
		}
	}
	// Detached under the lock, so nothing racing this one closes the same
	// session twice.
	sessions := make([]*Session, len(rows))
	releases := make([]func(), len(rows))
	for i, lr := range rows {
		sessions[i], releases[i] = lr.sess, lr.release
		lr.sess, lr.release = nil, nil
	}
	r.mu.Unlock()

	// Meta outside the lock: it takes the session's own mutex, which a journal
	// read or write holds for as long as the disk takes.
	metas := make([]session.Meta, len(sessions))
	for i, s := range sessions {
		metas[i] = s.Local.Meta()
	}

	r.mu.Lock()
	for i, lr := range rows {
		r.markClosedLocked(lr, metas[i])
	}
	if len(rows) > 0 {
		r.saveLocked()
	}
	r.mu.Unlock()

	// Together rather than one after another. Closing one conversation runs its
	// SessionEnd hook and waits for a turn to unwind, each bounded at five
	// seconds; done in sequence, ten open runs is a Ctrl-C that appears to hang
	// for a minute and a half.
	var wg sync.WaitGroup
	for i := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			closeSession(sessions[i], releases[i])
		}()
	}
	wg.Wait()
}

// markClosedLocked records that a row's session is gone, keeping what the
// session learned about itself.
func (r *Runs) markClosedLocked(lr *liveRun, meta session.Meta) {
	if meta.ID != "" {
		lr.rec.SessionID = meta.ID
	}
	if meta.Title != "" {
		lr.rec.Title = meta.Title
	}
	lr.rec.Status = RunClosed
	lr.rec.Updated = r.now()
}

// markPausedLocked records that a row's session was stopped on purpose and may
// come back: what the session learned about itself is kept, and the status says
// paused rather than closed, because a pause is a promise that the conversation
// continues under its own id.
func (r *Runs) markPausedLocked(lr *liveRun, meta session.Meta) {
	if meta.ID != "" {
		lr.rec.SessionID = meta.ID
	}
	if meta.Title != "" {
		lr.rec.Title = meta.Title
	}
	lr.rec.Status = RunPaused
	lr.rec.Updated = r.now()
}

// openWait bounds how long a shutdown waits for a run that is still being
// opened. It is a backstop rather than a duration anything is expected to take.
const openWait = 30 * time.Second

// waitFor waits on wg for at most d, and reports whether it finished. The
// goroutine outlives a timeout, which is what the bound is for: the process is
// on its way out and work that will not finish should not decide when it gets
// there.
func waitFor(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// SetModels makes models the registry every live run switches models against.
func (r *Runs) SetModels(models *llm.Registry) {
	r.mu.Lock()
	var live []*Session
	for _, lr := range r.byID {
		if lr.sess != nil {
			live = append(live, lr.sess)
		}
	}
	r.mu.Unlock()
	for _, s := range live {
		s.Local.SetModelRegistry(models)
	}
}

// liveLocked counts the conversations with a session attached.
func (r *Runs) liveLocked() int {
	n := 0
	for _, lr := range r.byID {
		if lr.sess != nil {
			n++
		}
	}
	return n
}

// sync copies back what a session only knows about itself once it has had a
// turn. It is called after a submit, so that a daemon killed without a chance
// to close its runs leaves records that can still be found and still have a
// name - which closing them is otherwise the only thing that does.
//
// It writes the table only when something actually changed, so the ordinary
// message costs a comparison.
func (r *Runs) sync(id string, sess *Session) {
	meta := sess.Local.Meta()
	r.mu.Lock()
	lr := r.byID[id]
	if lr == nil {
		r.mu.Unlock()
		return
	}
	changed := false
	if meta.ID != "" && lr.rec.SessionID != meta.ID {
		lr.rec.SessionID, changed = meta.ID, true
	}
	if meta.Title != "" && lr.rec.Title != meta.Title {
		lr.rec.Title, changed = meta.Title, true
	}
	if !changed {
		r.mu.Unlock()
		return
	}
	lr.rec.Updated = r.now()
	lr.version++
	r.saveLocked()
	r.mu.Unlock()

	r.publish(id)
}

// row reads one record and its session under the lock, so that everything after
// it works on a consistent pair rather than on a row another goroutine is
// closing.
func (r *Runs) row(id string) (Run, *Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lr := r.byID[id]
	if lr == nil {
		return Run{}, nil, ErrNoRun
	}
	return lr.rec, lr.sess, nil
}

// saveLocked writes the table. It is called with the lock held, so the order
// the rows changed in is the order they reach the file: a save outside it could
// overwrite a newer table with an older one, and File.Save is last-write-wins.
//
// A table that cannot be written is logged and not returned. The run the person
// just started is live either way, and refusing it because the daemon could not
// take a note would lose the conversation to protect the record of it.
func (r *Runs) saveLocked() {
	if err := r.writeLocked(); err != nil {
		slog.Error("the run table could not be written", "path", r.file.Path(), "err", err)
	}
}

func (r *Runs) writeLocked() error {
	if r.file == nil {
		return nil
	}
	table := make([]Run, 0, len(r.order))
	for _, id := range r.order {
		if lr := r.byID[id]; lr != nil {
			table = append(table, lr.rec)
		}
	}
	if last := runIDPrefix + strconv.Itoa(r.next); r.next > 0 && r.byID[last] == nil {
		table = append(table, Run{ID: last, Status: RunRemoved})
	}
	return r.file.Save(table)
}

// view is the record plus what the live session knows. It takes no lock of the
// registry's, so a caller may call it after releasing one.
func view(rec Run, sess *Session) RunView {
	v := RunView{Run: rec}
	if sess == nil || sess.Local == nil {
		return v
	}
	v.Live = true
	v.Running = sess.Local.Running()
	v.Step = !sess.Local.AutoMode()
	_, pending := sess.Local.Pending()
	v.Waiting = pending != nil
	v.Seq = sess.Local.Seq()
	// One snapshot, not two: a reset landing between them would give a view the
	// new conversation's id over the old one's name.
	m := sess.Local.Meta()
	v.SessionID = sessionID(rec, m)
	// A title a session has not been given is left alone rather than copied
	// over: the record's is what the run was opened with, and blanking it here
	// would lose it.
	if m.Title != "" {
		v.Title = m.Title
	}
	return v
}

// sessionID is which id the journal for this run is keyed by: the live
// session's where it has one, and the record's otherwise. It takes the meta the
// caller has already read, so a caller that needs the title too reads the
// session once.
//
// The two agree for the whole of an ordinary run - the record is stamped from
// the session at creation, and a session is given its id when it is built. They
// come apart only for a session that takes a new identity mid-run, which
// uisession.Reset and uisession.Load do and no daemon path reaches today. It is
// one function because a reader and a timeline disagreeing about which journal
// a run has is the kind of bug that only shows up in that one case.
func sessionID(rec Run, m session.Meta) string {
	if m.ID != "" {
		return m.ID
	}
	return rec.SessionID
}

// closeSession ends the conversation and releases whatever was allocated
// alongside it, in that order: Close runs the SessionEnd hook and waits for a
// turn to unwind, and the environment the hook runs in has to still be there.
//
// It saves after closing, never before. The session persists itself at the end
// of every turn, so the messages are already safe; what a turn does not write
// is metadata changed between turns, and switching model is exactly that - a
// conversation resumed in the terminal would come back on the model it was
// switched away from. Close cancels a running turn and waits a bounded time for
// it; a turn still running after that is left to save itself as it ends, which
// Save does not race. Saving first, as this did, read those messages while the
// turn goroutine was still producing them.
func closeSession(sess *Session, rel func()) {
	if sess != nil && sess.Local != nil {
		sess.Local.Close()
		if err := sess.Local.Save(); err != nil {
			slog.Error("a run's conversation could not be saved", "err", err)
		}
	}
	release(rel)
}

// discardSession throws a session away without ending it as a conversation:
// for a session that was built and is being released before it ever carried
// the run's own messages - a resume whose restore failed, or whose row went -
// closing and saving would write an empty transcript under the throwaway id
// the session was built with, a file nothing points at and nothing collects.
// Discard ends the session and blocks any later save; the environment still
// gets released.
func discardSession(sess *Session, rel func()) {
	if sess != nil && sess.Local != nil {
		sess.Local.Discard()
	}
	release(rel)
}

// release calls what Opened handed back, if anything. It is a function rather
// than a nil check at each site because Release is documented as running once
// per run, and three of the four sites are error paths.
func release(rel func()) {
	if rel != nil {
		rel()
	}
}
