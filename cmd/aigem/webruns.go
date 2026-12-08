package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/gigovich/aigem/internal/agent"
	"github.com/gigovich/aigem/internal/auth"
	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/llm"
	"github.com/gigovich/aigem/internal/runner"
	"github.com/gigovich/aigem/internal/store"
	"github.com/gigovich/aigem/internal/web"
)

// The daemon's half of a run: how one conversation is assembled from the
// environment the daemon loaded once.
//
// It is here rather than in internal/runner because everything in it is a
// choice this binary makes - which model to open, what a turn costs, what the
// system prompt is built from - and putting it behind the registry would mean
// internal/llm and internal/auth behind every test of the table.

// The defaults a browser session runs with. They are the flag defaults the
// terminal uses, stated again rather than shared, because `aigem web` takes no
// flags for them yet and a daemon that silently ran at a different temperature
// than the terminal would be a difference nobody could see. The compaction
// percent is shared instead, through compactAtPct in settings.json.
const (
	webTemp         = 0.3
	webEvictAt      = 65
	webKeepTurns    = 10
	webKeepTools    = 8
	webCompactAuto  = true
	webRunTableName = "runs.json"
)

// webRuntime is what the daemon holds for the whole of its life: the project
// registry, whose environments the runs share, and the model registry the
// operator configured.
//
// One environment per project, not one per run: the skills, the subagents, the
// hooks configuration and the MCP servers belong to the project, and a second
// copy of them would be a second set of stdio servers for the same project.
// What a run gets of its own is the tools registry and the model handle, which
// is exactly what internal/runner says must never be shared.
type webRuntime struct {
	models   *atomic.Pointer[llm.Registry]
	projects *runner.Projects
}

// newRuns builds the daemon's run table, kept in stateDir.
func (rt *webRuntime) newRuns(stateDir string, notify func(runner.RunView)) (*runner.Runs, error) {
	return runner.NewRuns(runner.RunsConfig{
		Open: rt.openRun, Notify: notify,
		Store: store.New[[]runner.Run](filepath.Join(stateDir, webRunTableName)),
	})
}

// openRun assembles one conversation.
//
// It is the browser's equivalent of what main does for the terminal, and it is
// deliberately the same shape: the same runner.Spec, built by the same package,
// so the two front-ends cannot drift into holding conversations that behave
// differently.
func (rt *webRuntime) openRun(ctx context.Context, req runner.RunRequest) (
	*runner.Session, runner.Opened, error,
) {
	env, release, err := projectEnv(ctx, rt.projects, req.ProjectID, true)
	if err != nil {
		return nil, runner.Opened{}, err
	}
	// The project stays held from here until the session is detached; every
	// way out short of that gives it back.
	opened := false
	defer func() {
		if !opened {
			release()
		}
	}()
	root := req.Root(env.Cwd)
	reg, err := env.NewToolsAt(root)
	if err != nil {
		return nil, runner.Opened{}, err
	}
	// Directories the person has already approved for this project are read
	// without asking again; everything else is asked about on the socket.
	reg.SetPathGrants(true)

	models := rt.models.Load()
	ref := req.Model
	if ref == "" {
		ref = preferredModelRef(models)
	}
	if ref == "" {
		return nil, runner.Opened{}, errors.New(
			"no model is ready: add one on the Models screen and sign in to its provider")
	}
	backend, _, info, err := auth.OpenModel(models, ref, defaultMaxTokens)
	if err != nil {
		return nil, runner.Opened{}, fmt.Errorf("could not open %s: %w", ref, err)
	}
	ctxSize := info.ContextWindow
	if ctxSize <= 0 {
		ctxSize = runner.DefaultCtxSize
	}

	// Rebuilt rather than captured, so that an edit to AGENTS.md or CLAUDE.md
	// takes effect on the next fresh conversation without a restart. It marks
	// the injected files in this run's own registry, so read_file returns a
	// note instead of re-emitting what is already in the prompt.
	buildSystem := func() string {
		sp, injected := env.SystemPromptAt(root)
		reg.MarkInContext(injected)
		return sp
	}
	title := req.Title
	if title == "" {
		title = env.SessionTitle
	}
	backendRef := webModelRef(backend)
	sess := runner.NewSession(runner.Spec{
		Mode:    req.Mode,
		Profile: req.Profile,
		WrapUp:  req.WrapUp,
		Tools:   reg,
		Backend: backendRef,
		Models:  models,
		Agents:  env.Agents,
		Skills:  env.Skills,
		Hooks:   env.Hooks,
		Project: env.ProjectAt(root),
		System:  buildSystem(),
		Title:   title,
		// A conversation started in a browser runs the person's own hooks, and
		// a hook that is told nothing about where it is running would resolve
		// paths against wherever the daemon happens to have been started.
		Cwd:           root,
		RebuildSystem: buildSystem,
		Temp:          webTemp,
		MaxTokens:     defaultMaxTokens,
		CtxSize:       ctxSize,
		Compact: agent.CompactConfig{
			Auto:         webCompactAuto,
			CtxSize:      ctxSize,
			CompactAtPct: config.CompactAtPct(),
			EvictAtPct:   webEvictAt,
			KeepTurns:    webKeepTurns,
			KeepTools:    webKeepTools,
		},
	})
	sess.HandleCommands(env.Skills, env.MCP)
	// Approving the project's skills has to reach every live conversation, not
	// just the one that asked.
	if err := env.Attach(sess); err != nil {
		sess.Local.Close()
		return nil, runner.Opened{}, err
	}
	opened = true
	return sess, runner.Opened{
		Model:   info.Ref(),
		Root:    root,
		Release: func() { env.Detach(sess); release() },
	}, nil
}

func webModelRef(backend llm.Backend) *llm.Ref {
	ref := llm.NewRef(backend)
	ref.OnLimits(func(limits llm.Limits) {
		if err := llm.SaveLimits(limits); err != nil {
			slog.Error("provider limits could not be saved", "provider", limits.Provider, "err", err)
		}
	})
	return ref
}

// notifier carries a mutation to the connected pages.
//
// It exists because of an ordering the wiring cannot avoid: the run registry
// and the backend are both built before the daemon, since the daemon is served
// out of them. The server is filled in as soon as there is one, and anything
// published before that is dropped rather than queued - there is no page
// connected to hear it, because nothing is serving yet.
type notifier struct {
	mu   sync.Mutex
	srv  *web.Server
	wake func()
}

// wakes sets what a ticket or project change wakes: the dispatcher, once it exists.
func (n *notifier) wakes(f func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.wake = f
}

func (n *notifier) dispatch() {
	n.mu.Lock()
	wake := n.wake
	n.mu.Unlock()
	if wake != nil {
		wake()
	}
}

func (n *notifier) to(srv *web.Server) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.srv = srv
}

func (n *notifier) publish(kind string, data any) {
	n.mu.Lock()
	srv := n.srv
	n.mu.Unlock()
	if srv == nil {
		return
	}
	srv.Publish(kind, data)
}

// publishRun is the registry's own callback shape: it takes the runner's view
// and names the one kind a run change is ever announced as.
func (n *notifier) publishRun(v runner.RunView) { n.publish("run.updated", webRun(v)) }

// publishProject is the projects registry's own callback shape, the same way.
func (n *notifier) publishProject(v runner.ProjectView) {
	n.publish("project.updated", webProject(v))
	n.dispatch()
}

// publishTicket names the ticket that changed; a page re-reads its list rather than
// patching it, so the frame carries the address and not the record.
func (n *notifier) publishTicket(project string, v runner.TicketView) {
	n.publish("ticket.updated", map[string]string{"projectId": project, "id": v.ID})
	n.dispatch()
}

func sharedModels(reg *llm.Registry) *atomic.Pointer[llm.Registry] {
	p := new(atomic.Pointer[llm.Registry])
	p.Store(reg)
	return p
}
