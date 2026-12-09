package uisession

import (
	"errors"
	"io/fs"
	"time"

	"github.com/gigovich/aigem/internal/hooks"
	"github.com/gigovich/aigem/internal/session"
	"github.com/gigovich/aigem/internal/tools"
)

// A session gets its id on its first turn, not when it is created. An empty
// conversation someone opened and walked away from is not worth a file, and the
// id is derived from the moment work actually started.
func (l *Local) beginLocked(title string) {
	if l.metaEmitted {
		return
	}
	if l.id == "" {
		l.start = time.Now()
		l.id = session.NewID(l.start)
	}
	if l.title == "" { // a SessionStart hook may have named it already
		l.title = title
	}
	l.ag.SetSessionID(l.id)
	// Events emitted before the id existed - a client attaching, its presence -
	// belong to this conversation too, so the journal starts with them.
	if j, err := openJournal(l.id); err == nil {
		l.journal = j
		for _, ev := range l.ring {
			j.append(ev)
		}
	}
	l.emitLocked(l.metaEventLocked())
	l.metaEmitted = true
}

// Meta describes the conversation: its id, its title, and when it started. The
// id is empty until the first turn.
func (l *Local) Meta() session.Meta {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.metaLocked()
}

func (l *Local) metaLocked() session.Meta {
	m := session.Meta{ID: l.id, Title: l.title, Created: l.start}
	if l.modelRef != nil {
		m.Model = l.modelRef()
	}
	return m
}

func (l *Local) metaEventLocked() Event {
	meta := l.metaLocked()
	return Event{
		Kind: KindSessionMeta, ID: meta.ID, Text: meta.Title,
		Name: meta.Model, Ctx: l.ctxSize,
	}
}

// SetTitle renames the conversation.
func (l *Local) SetTitle(title string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.title = title
	l.emitLocked(l.metaEventLocked())
}

// Save persists the conversation. It is a no-op after Discard, before the
// first turn, when there is nothing to resume into, and while a turn is
// running: the turn owns the messages and saves them when it ends.
func (l *Local) Save() error {
	l.saveMu.Lock()
	defer l.saveMu.Unlock()
	if l.discarded {
		return nil
	}
	l.mu.Lock()
	if l.running {
		l.mu.Unlock()
		return nil
	}
	write := l.snapshotLocked()
	l.mu.Unlock()
	return write()
}

// snapshotLocked copies the conversation while l.mu is held and returns the
// write, which runs without it. Once a turn ends another may start and append
// to the agent's messages, so they are read before then.
func (l *Local) snapshotLocked() func() error {
	if l.id == "" || l.ag == nil {
		return func() error { return nil }
	}
	s := &session.Session{Meta: l.metaLocked(), Messages: l.ag.Messages()}
	arts := make(map[string]tools.FileChange, len(l.artifacts))
	for k, v := range l.artifacts {
		arts[k] = v
	}
	j := l.journal
	return func() error {
		j.putArtifacts(arts)
		return session.Save(s, time.Now())
	}
}

// Load restores a saved conversation into this session, replacing whatever it
// held. The stored session is returned so a front-end can rebuild its own view
// of it - the message history is what persists, and the timeline a UI draws is
// reconstructed from it.
func (l *Local) Load(id string) (*session.Session, error) {
	s, err := session.Load(id)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ag == nil {
		return nil, ErrClosed
	}
	l.ag.SetMessages(s.Messages)
	l.ag.SetSessionID(s.ID)
	l.id, l.title, l.start = s.ID, s.Title, s.Created
	l.metaEmitted = true
	l.artifacts = map[string]tools.FileChange{}
	l.reopenJournalLocked()
	l.emitLocked(l.metaEventLocked())
	return s, nil
}

// Reset saves the current conversation and starts an empty one: the agent's
// history, the tool policy, the artifacts and the identity all go. The system
// prompt is reassembled, so edits to the project's instruction files take
// effect without a restart.
func (l *Local) Reset() error {
	err := l.Save()

	l.mu.Lock()
	oldHooks, oldID := l.hooks, l.id
	newHooks := l.newHooks
	l.mu.Unlock()
	if oldHooks != nil && oldID != "" {
		oldHooks.RunBounded(hooks.EventSessionEnd, hooks.Input{Source: "reset"}, 5*time.Second)
	}
	newID := ""
	var boundHooks *hooks.Runner
	var start hooks.Decision
	if newHooks != nil {
		newID = session.NewID(time.Now())
		boundHooks = newHooks(newID)
		if boundHooks != nil {
			start = boundHooks.RunBounded(hooks.EventSessionStart,
				hooks.Input{Source: "startup"}, 10*time.Second)
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ag != nil {
		l.ag.Reset()
		l.ag.SetHooks(boundHooks)
		// The new conversation's own hook context replaces the old one's, and is
		// kept so that a later rebuild does not drop it.
		l.startContext = start.Context
		if l.rebuildSystem != nil {
			l.ag.SetSystem(l.systemLocked())
		}
	}
	l.toolPolicy = map[string]string{}
	l.artifacts = map[string]tools.FileChange{}
	if l.journal != nil {
		l.journal.close()
	}
	l.journal = nil
	// The retained history belongs to the conversation just ended. Leaving it
	// would have beginLocked replay it into the next one's journal, so a fresh
	// conversation would open with the previous one's transcript above it.
	l.ring = nil
	l.thinking.Reset()
	l.seq = 0
	if newHooks != nil {
		l.hooks = boundHooks
		l.id, l.title, l.start = newID, start.SessionTitle, time.Now()
		l.metaEmitted = false
	} else {
		l.id, l.title, l.start = "", "", time.Time{}
	}
	l.emitLocked(l.metaEventLocked())
	return err
}

// reopenJournalLocked attaches to a resumed conversation's journal and picks the
// sequence up where it left off. Numbering restarts at 1 in every process, so
// appending without this would write a second event under a number the file
// already uses, and a client asking for everything after it would get the wrong
// half of two conversations. Since an oversized tool result is also stored under
// its seq, it would write over that conversation's body as well - a stored event
// still saying it has one, over bytes from a different turn.
//
// Which is why a journal that cannot be read through is not appended to at all.
// "Not there" is the ordinary case and numbering from zero is right for it; any
// other failure means the file exists, holds numbers this process cannot see,
// and is one this process must not add to. A session that gives up its journal
// still replays from memory for as long as it is running; one that renumbers
// over an unread journal damages the record on disk.
func (l *Local) reopenJournalLocked() {
	if l.journal != nil {
		l.journal.close()
	}
	l.journal = nil
	// The in-memory history describes the conversation just replaced, so it is
	// dropped rather than spliced onto the one being resumed.
	l.ring = nil
	l.thinking.Reset()
	prior, err := ReadJournal(l.id, 0)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
	// The highest, not the last: a journal that a previous process already wrote
	// out of order must not hand back a number still in use.
	for _, ev := range prior {
		if ev.Seq > l.seq {
			l.seq = ev.Seq
		}
	}
	if j, err := openJournal(l.id); err == nil {
		l.journal = j
	}
}

// SetRebuildSystem installs the system-prompt assembler after construction,
// for a caller that only has it once the session exists.
func (l *Local) SetRebuildSystem(f func() string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rebuildSystem = f
}

// RebuildSystem reassembles the system prompt in place, for a front-end that
// has changed something the prompt is built from without starting over.
func (l *Local) RebuildSystem() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ag != nil && l.rebuildSystem != nil {
		l.ag.SetSystem(l.systemLocked())
	}
}
