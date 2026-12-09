package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gigovich/aigem/internal/auth"
	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/llm"
	"github.com/gigovich/aigem/internal/runner"
	"github.com/gigovich/aigem/internal/skill"
	"github.com/gigovich/aigem/internal/store"
	"github.com/gigovich/aigem/internal/uisession"
	"github.com/gigovich/aigem/internal/web"
)

// webBackend is the wiring internal/web is deliberately unable to do itself:
// the web package declares what it needs and never imports internal/runner or
// internal/llm, so the binary is the one place that knows how a model
// reference is resolved and what this build is called.
type webBackend struct {
	version string
	// models is the configured providers, replaced whole when a model is added
	// or removed.
	models *atomic.Pointer[llm.Registry]
	// modelsMu orders the adds and removes, so the registry stored last is the
	// one written last.
	modelsMu sync.Mutex
	// runs is the daemon's conversations. Everything under /api/runs is this
	// registry, translated.
	runs *runner.Runs
	// root is the canonical directory new projects are picked from.
	root     string
	projects *runner.Projects
	tickets  *runner.Tickets
	// ticketRuns drives tickets with runs. It is set after construction, because its
	// Finished callback records activity through this backend.
	ticketRuns *runner.TicketRuns

	activity   *store.Log[web.Activity]
	activityMu sync.Mutex
	notify     func(string, any)

	flowMu       sync.Mutex
	flows        map[string]*auth.Flow
	flowOrder    []string
	flowSeq      uint64
	flowStarting map[string]int
	flowWG       sync.WaitGroup
	flowCtx      context.Context
	flowCancel   context.CancelFunc
	closed       bool
	closeOnce    sync.Once
	beginFlow    func(context.Context, string) (*auth.Flow, error)

	skillMu sync.Mutex
	// pending memoises what each project's skills are waiting on, keyed by
	// project id. Answering it means reading and hashing every SKILL.md, and
	// how many there are is the project's choice, so a page polling the listing
	// would otherwise pay for the whole tree once a second. Short enough that a skill added by hand shows up while the
	// person is still looking at the screen.
	pending map[string]pendingMemo
}

// pendingMemo is what a project's skills are waiting on, and when that was read.
type pendingMemo struct {
	at  time.Time
	val *skill.PendingSkills
}

// The interfaces internal/web declares are satisfied here or nowhere: the
// Server holds one Backend and reaches each route's seam by type assertion, so
// a method whose signature drifts does not fail to compile - it silently
// unbinds the route, which then answers 501 and disappears from /api/meta.
// These lines are what turns that into a build failure.
var (
	_ web.Backend         = (*webBackend)(nil)
	_ web.RunsBackend     = (*webBackend)(nil)
	_ web.ModelsBackend   = (*webBackend)(nil)
	_ web.AuthBackend     = (*webBackend)(nil)
	_ web.SkillsBackend   = (*webBackend)(nil)
	_ web.CommandsBackend = (*webBackend)(nil)
	_ web.ProjectsBackend = (*webBackend)(nil)
	_ web.TicketsBackend  = (*webBackend)(nil)
	_ web.UsageBackend    = (*webBackend)(nil)
	_ web.ActivityBackend = (*webBackend)(nil)
	_ web.FeatureBackend  = (*webBackend)(nil)
	_ web.BackendShutdown = (*webBackend)(nil)
)

// webBackendConfig is everything the daemon hands its adapter. It is one struct
// rather than a parameter list because most of its fields are optional in the
// same way - a test builds an adapter for one screen - and because a field
// added here is then named at every call site.
type webBackendConfig struct {
	version  string
	models   *atomic.Pointer[llm.Registry]
	runs     *runner.Runs
	root     string
	projects *runner.Projects
	tickets  *runner.Tickets
	activity *store.Log[web.Activity]
	notify   func(string, any)
	// beginFlow starts a provider login. It is here so that a test can drive the
	// bookkeeping around one - the caps, the eviction, the shutdown - without
	// binding the fixed OAuth callback port or talking to a provider.
	beginFlow func(context.Context, string) (*auth.Flow, error)
}

func newWebBackend(cfg webBackendConfig) *webBackend {
	if cfg.models == nil {
		cfg.models = sharedModels(defaultModelRegistry())
	}
	if cfg.beginFlow == nil {
		cfg.beginFlow = auth.Begin
	}
	flowCtx, flowCancel := context.WithCancel(context.Background())
	return &webBackend{
		version: cfg.version, models: cfg.models, runs: cfg.runs, root: cfg.root, projects: cfg.projects,
		tickets:  cfg.tickets,
		activity: cfg.activity, notify: cfg.notify,
		flows: map[string]*auth.Flow{}, flowStarting: map[string]int{}, pending: map[string]pendingMemo{},
		beginFlow: cfg.beginFlow, flowCtx: flowCtx, flowCancel: flowCancel,
	}
}

// Unavailable names what this daemon was not given what it needs to serve. A
// page is told the screen does not exist rather than shown one that can never
// hold anything: without a state directory there is no activity feed to read,
// and without a project registry there are no skills or commands to list.
func (b *webBackend) Unavailable() []string {
	var out []string
	if b.activity == nil {
		out = append(out, "activity")
	}
	if b.runs == nil {
		out = append(out, "runs")
	}
	if b.projects == nil {
		out = append(out, "projects", "skills", "commands")
	}
	if b.tickets == nil || b.projects == nil {
		out = append(out, "tickets")
	}
	return out
}

// Meta reads the saved preference and the credential store on every call
// rather than caching the answer. Both change while the daemon runs - signing a
// provider in and picking a model are things the UI itself does - and a cached
// default model would go on naming a provider the operator has just signed out
// of. It is a couple of small file reads, on a route a page asks for once.
func (b *webBackend) Meta(_ context.Context) (web.Meta, error) {
	models, roles := b.models.Load(), config.LoadPrefs().Roles
	return web.Meta{
		Version:          b.version,
		DefaultModel:     preferredModelRef(models),
		PlannerModel:     savedModelRef(models, roles[config.RolePlanner]),
		ImplementerModel: savedModelRef(models, roles[config.RoleImplementer]),
	}, nil
}

const (
	// maxArtifactChange is the largest change this route carries the content
	// of - both versions of the file together. A quarter of a megabyte is a
	// very large source file and a small fraction of what a generated one can
	// be.
	maxArtifactChange = 256 << 10
	// maxArtifactBody is the budget for the contents in one response. A run
	// that touched a hundred files is a real run; a hundred files' worth of
	// content in one JSON document is not a page anyone can render.
	maxArtifactBody = 4 << 20
)

// The run half of the backend: the registry's answers, translated into the
// shapes internal/web marshals and the errors it maps to status codes.

// haveRuns guards the routes that reach the registry. A daemon can be built
// without one - the run seam is satisfied by this type and not by what it was
// handed - and the alternative to answering here is a handler goroutine
// dereferencing nil. Unavailable() keeps the feature map in step, so a page is
// told the screen does not exist rather than having to discover this.
func (b *webBackend) haveRuns() error {
	if b.runs == nil {
		return web.ErrUnavailable
	}
	return nil
}

func (b *webBackend) Runs(context.Context) ([]web.Run, error) {
	if err := b.haveRuns(); err != nil {
		return nil, err
	}
	views := b.runs.List()
	out := make([]web.Run, 0, len(views))
	for _, v := range views {
		out = append(out, webRun(v))
	}
	return out, nil
}

func (b *webBackend) OpenRun(ctx context.Context, req web.NewRun) (web.Run, error) {
	if err := b.haveRuns(); err != nil {
		return web.Run{}, err
	}
	v, err := b.runs.Create(ctx, b.runRequest(req))
	if err != nil {
		return web.Run{}, webRunError(err)
	}
	out := webRun(v)
	b.recordActivity(web.Activity{Kind: "run.created", Text: "Run created", RunRef: out.ID})
	return out, nil
}

// runRequest gives a conversation in a project the project's ticket tools.
func (b *webBackend) runRequest(req web.NewRun) runner.RunRequest {
	run := runner.RunRequest{Mode: runner.Mode(req.Mode), Title: req.Title, Model: req.Model, ProjectID: req.ProjectID}
	if b.ticketRuns != nil && req.ProjectID != "" {
		run.Tools = b.ticketRuns.ChatTools(req.ProjectID)
	}
	return run
}

func (b *webBackend) Run(_ context.Context, id string) (web.Run, error) {
	if err := b.haveRuns(); err != nil {
		return web.Run{}, err
	}
	v, err := b.runs.Get(id)
	if err != nil {
		return web.Run{}, webRunError(err)
	}
	return webRun(v), nil
}

func (b *webBackend) RemoveRun(_ context.Context, id string) error {
	if err := b.haveRuns(); err != nil {
		return err
	}
	// Conditional, the way a person working through a list of runs deletes: a
	// run that is still live or mid-transition is refused with a conflict
	// before the ticket is let go, so a stale tab cannot delete work that has
	// since been resumed.
	remove := b.runs.RemoveInactive
	if b.ticketRuns != nil {
		remove = b.ticketRuns.RemoveInactive
	}
	if err := remove(id); err != nil {
		return webRunError(err)
	}
	// No RunRef: the run it would link to is gone.
	b.recordActivity(web.Activity{Kind: "run.removed", Text: "Deleted run " + id})
	return nil
}

func (b *webBackend) StopRun(_ context.Context, id string) error {
	if err := b.haveRuns(); err != nil {
		return err
	}
	stop := b.runs.Stop
	if b.ticketRuns != nil {
		stop = b.ticketRuns.Stop
	}
	return webRunError(stop(id))
}

// PauseRun stops a live run and keeps it resumable. A run the ticket
// coordinator drives pauses through it, so the ticket stays the run's and the
// interrupted turn decides nothing; a chat run pauses in the registry, through
// the coordinator when there is one, which leaves it exactly as it was.
func (b *webBackend) PauseRun(_ context.Context, id string) error {
	if err := b.haveRuns(); err != nil {
		return err
	}
	pause := b.runs.Pause
	if b.ticketRuns != nil {
		pause = b.ticketRuns.Pause
	}
	return webRunError(pause(id))
}

// ResumeRun brings a paused run back under its own id. A run the ticket
// coordinator drives resumes through it - the same ticket, role, worktree and
// tools, and one new turn that continues the saved work - and a chat run comes
// back with the project tools it was opened with. Without a coordinator there
// is nothing driving tickets, so the record alone rebuilds the session.
func (b *webBackend) ResumeRun(ctx context.Context, id string) error {
	if err := b.haveRuns(); err != nil {
		return err
	}
	if b.ticketRuns != nil {
		_, err := b.ticketRuns.Resume(ctx, id)
		return webRunError(err)
	}
	_, err := b.runs.Resume(ctx, id, runner.RunRequest{})
	return webRunError(err)
}

func (b *webBackend) RunEvents(_ context.Context, id string, since uint64, limit int) (
	[]web.RunEvent, error,
) {
	if err := b.haveRuns(); err != nil {
		return nil, err
	}
	evs, err := b.runs.Events(id, since, limit)
	if err != nil {
		return nil, webRunError(err)
	}
	out := make([]web.RunEvent, 0, len(evs))
	for _, ev := range evs {
		enc, err := json.Marshal(ev)
		if err != nil {
			// The whole page would be a hole with one event missing from the
			// middle of it, so this is the daemon's failure and not a partial
			// answer dressed up as a timeline.
			return nil, fmt.Errorf("encoding event %d of run %s: %w", ev.Seq, id, err)
		}
		out = append(out, enc)
	}
	return out, nil
}

func (b *webBackend) RunBlob(_ context.Context, id string, seq uint64) (string, error) {
	if err := b.haveRuns(); err != nil {
		return "", err
	}
	body, err := b.runs.Blob(id, seq)
	if err != nil {
		return "", webRunError(err)
	}
	return body, nil
}

func (b *webBackend) WatchRun(_ context.Context, id string, c web.RunClient, since uint64) (
	web.RunStream, error,
) {
	if err := b.haveRuns(); err != nil {
		return nil, err
	}
	events, detach, err := b.runs.Subscribe(id,
		uisession.Client{Kind: c.Kind, Label: c.Label}, since)
	if err != nil {
		return nil, webRunError(err)
	}
	s := &runStream{out: make(chan web.RunEvent), detach: detach, done: make(chan struct{})}
	go s.encode(events)
	return s, nil
}

func (b *webBackend) RunArtifacts(_ context.Context, id string) ([]web.Artifact, error) {
	if err := b.haveRuns(); err != nil {
		return nil, err
	}
	arts, err := b.runs.Artifacts(id)
	if err != nil {
		return nil, webRunError(err)
	}
	// Sorted, because the map is not: a page that redraws the list on every
	// poll must not shuffle it.
	paths := make([]string, 0, len(arts))
	for p := range arts {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]web.Artifact, 0, len(paths))
	budget := maxArtifactBody
	for _, p := range paths {
		c := arts[p]
		a := web.Artifact{
			Path: c.Path, Created: c.Created,
			OldBytes: len(c.Old), NewBytes: len(c.New),
		}
		// A file the agent changed can be any size, and both versions of it are
		// already in memory; putting them in a response copies them again, and
		// the encoder buffers the whole array before a byte goes out. The list
		// of what changed is always complete - it is only the content that is
		// rationed.
		switch size := len(c.Old) + len(c.New); {
		case size > maxArtifactChange, size > budget:
			a.Truncated = true
		default:
			budget -= size
			a.Old, a.New = c.Old, c.New
		}
		out = append(out, a)
	}
	return out, nil
}

func (b *webBackend) ApplyRunOp(_ context.Context, id string, op web.RunOp) error {
	if err := b.haveRuns(); err != nil {
		return err
	}
	images := make([]llm.Image, 0, len(op.Images))
	for _, im := range op.Images {
		images = append(images, llm.Image{MediaType: im.MediaType, Data: im.Data})
	}
	return webRunError(b.runs.Apply(id, runner.RunOp{
		Op:       op.Op,
		Text:     op.Text,
		Images:   images,
		ID:       op.ID,
		Decision: uisession.Decision(op.Decision),
		By:       op.Label,
		Name:     op.Name,
		Args:     op.Args,
		On:       op.On,
		Ref:      op.Ref,
		Persist:  op.Persist,
	}))
}

// runStream turns the session's events into encoded frames on their own
// goroutine, so that a slow encode is not something the session's fan-out waits
// for - and so that internal/web never sees the event type.
type runStream struct {
	out    chan web.RunEvent
	detach func()
	done   chan struct{}
	once   sync.Once
}

func (s *runStream) Events() <-chan web.RunEvent { return s.out }

// Close detaches and unblocks the encoder. It is idempotent, as the interface
// promises: the handler defers it and may also close early.
func (s *runStream) Close() {
	s.once.Do(func() {
		close(s.done)
		s.detach()
	})
}

// encode forwards until the session's stream ends or the client goes away. It
// owns the channel it writes to, so it is the one that closes it - which is how
// the reader learns the run has ended.
func (s *runStream) encode(events <-chan uisession.Event) {
	defer close(s.out)
	for ev := range events {
		enc, err := json.Marshal(ev)
		if err != nil {
			// One event that cannot be encoded is not a reason to end the
			// conversation, and the client sees a gap in the sequence, which is
			// the same thing it already handles after a drop.
			slog.Error("a run event could not be encoded", "seq", ev.Seq, "err", err)
			continue
		}
		select {
		case s.out <- enc:
		case <-s.done:
			return
		}
	}
}

func webRun(v runner.RunView) web.Run {
	return web.Run{
		ID: v.ID, SessionID: v.SessionID, ProjectID: v.ProjectID, Mode: string(v.Mode), Title: v.Title,
		Model: v.Model, Root: v.Root, Status: string(v.Status),
		TicketID: v.TicketID, Worktree: v.Worktree, Branch: v.Branch,
		Created: v.Created, Updated: v.Updated,
		Live: v.Live, Running: v.Running, Waiting: v.Waiting, Step: v.Step, Seq: v.Seq,
	}
}

// webRunError classifies what the registry reports.
//
// The default is a Refusal, which is the opposite of the usual instinct and is
// the right way round here: this daemon serves one signed-in person on their own
// machine, and almost everything that can go wrong with a run is something they
// can act on - a provider that is not signed in, an approval somebody else
// answered first, a command that does not exist. Hiding those behind "the
// daemon could not carry that out" would leave the operator with a button that
// stops working and no way to find out why.
//
// The exception is the daemon's own state. A registry that is shutting down is
// not the client's mistake, and telling a page it made one would be a lie it
// would then show to the person.
func webRunError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, runner.ErrNoRun):
		return web.ErrNoRun
	case errors.Is(err, runner.ErrNoBlob):
		return web.ErrNoBlob
	case errors.Is(err, runner.ErrRunClosed), errors.Is(err, uisession.ErrClosed):
		// The second is the same answer arriving from further in: the table
		// handed out a session that was closed underneath it between the lookup
		// and the call. A client keys on the status code, and "session closed"
		// as a 400 is a refusal it cannot act on.
		return web.ErrRunClosed
	case errors.Is(err, uisession.ErrTruncated):
		return web.ErrHistoryGone
	case errors.Is(err, runner.ErrNoProject):
		return web.ErrNoProject
	case errors.Is(err, runner.ErrRunState):
		// The registry's own sentence names the run and the state it is in,
		// which is what tells the person to pause, stop or reload first; the
		// wrapped sentinel decides the 409.
		return web.Conflict(err.Error())
	case errors.Is(err, runner.ErrTooManyRuns):
		// The sentinel decides the status code and the text says how many are
		// open, which is what tells the person to delete one rather than to wait.
		return web.Busy(err.Error())
	case errors.Is(err, runner.ErrRunsClosed):
		return err
	default:
		return web.Refuse(err)
	}
}
