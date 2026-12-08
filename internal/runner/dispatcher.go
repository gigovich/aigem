package runner

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

const dispatchEvery = 30 * time.Second

type DispatcherConfig struct {
	Projects   *Projects
	Tickets    *Tickets
	TicketRuns *TicketRuns
	// Started is told about every ticket the dispatcher started, as listed before the start,
	// with its new run.
	Started func(project string, v TicketView, run string)
}

// Dispatcher starts the oldest runnable tickets of every project with free slots. Its passes
// run one at a time on its own goroutine, so Wake is safe from inside the registries' notify.
type Dispatcher struct {
	projects *Projects
	tickets  *Tickets
	runs     *TicketRuns
	started  func(string, TicketView, string)

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}
	done   chan struct{}

	// held ignores wake-ups until the next tick; only the dispatcher's goroutine touches it.
	held bool
}

func NewDispatcher(cfg DispatcherConfig) *Dispatcher {
	d := newDispatcher(cfg)
	go d.loop()
	return d
}

func newDispatcher(cfg DispatcherConfig) *Dispatcher {
	ctx, cancel := context.WithCancel(context.Background())
	return &Dispatcher{
		projects: cfg.Projects, tickets: cfg.Tickets, runs: cfg.TicketRuns, started: cfg.Started,
		ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
}

// Wake asks for a pass. Wake-ups that arrive during a pass cause one more.
func (d *Dispatcher) Wake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Close cancels the start in flight and waits for the dispatcher to stop.
func (d *Dispatcher) Close() {
	d.cancel()
	<-d.done
}

func (d *Dispatcher) loop() {
	defer close(d.done)
	tick := time.NewTicker(dispatchEvery)
	defer tick.Stop()
	for d.pass() {
		select {
		case <-d.ctx.Done():
			return
		case <-d.wake:
		case <-tick.C:
			d.held = false
		}
	}
}

// pass fills the free slots of every project - runnable tickets first, then the open
// auto-plan tickets that were never planned - and reports whether the dispatcher goes on.
func (d *Dispatcher) pass() bool {
	if d.held {
		return true
	}
projects:
	for _, p := range d.projects.List() {
		if p.Slots == 0 || p.Paused {
			continue
		}
		views, err := d.tickets.List(p.ID)
		if err != nil {
			slog.Warn("the dispatcher could not read a project's tickets", "project", p.ID, "err", err)
			continue
		}
		// A parent's summary is not a run; a plan in progress holds a slot like an execution.
		running := 0
		for _, v := range views {
			if v.Status == TicketRunning && v.Progress == nil || v.Status == TicketPlanning {
				running++
			}
		}
		// Executions first, then the open auto-plan tickets that were never planned, each in
		// the order they were created.
		for _, plan := range []bool{false, true} {
			for _, v := range views {
				if running >= p.Slots {
					break
				}
				if plan != autoPlanWaits(v.Ticket, v.Progress != nil) {
					continue
				}
				if !plan && !v.Runnable {
					continue
				}
				if d.ctx.Err() != nil {
					return false
				}
				var run RunView
				var err error
				if plan {
					run, err = d.runs.Plan(d.ctx, p.ID, v.ID)
				} else {
					run, err = d.runs.Start(d.ctx, p.ID, v.ID)
				}
				switch {
				case err == nil:
					running++
					d.started(p.ID, v, run.ID)
				case errors.Is(err, ErrRunsClosed), d.ctx.Err() != nil:
					return false
				case errors.As(err, new(startingRefusal)), errors.Is(err, ErrNoTicket):
				case errors.As(err, new(*TicketRefusal)):
					if plan {
						// A person changed the ticket under the pass; it waits for the next one.
						continue
					}
					reason := "the dispatcher could not start it: " + err.Error()
					if b, berr := d.tickets.Block(p.ID, v.ID, reason); berr == nil {
						d.runs.finished(p.ID, b, reason)
					}
				default:
					slog.Warn("the dispatcher waits for its next tick", "project", p.ID, "ticket", v.ID,
						"err", err)
					d.held = true
					if errors.Is(err, ErrTooManyRuns) {
						return true
					}
					continue projects
				}
			}
		}
	}
	return true
}
