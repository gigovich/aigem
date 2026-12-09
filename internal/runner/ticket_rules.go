package runner

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	TicketOpen     = "open"
	TicketPlanning = "planning"
	TicketReview   = "review"
	TicketReady    = "ready"
	TicketRunning  = "running"
	TicketBlocked  = "blocked"
	TicketDone     = "done"
	TicketClosed   = "closed"
)

const ticketIDPrefix = "TCK-"

var ErrNoTicket = errors.New("runner: no such ticket")

// TicketRefusal is a change the ticket rules refuse. Reason is written for a person.
type TicketRefusal struct{ Reason string }

func (e *TicketRefusal) Error() string { return e.Reason }

func refuse(format string, a ...any) error {
	return &TicketRefusal{Reason: fmt.Sprintf(format, a...)}
}

type Comment struct {
	At   time.Time `json:"at"`
	By   string    `json:"by"`
	Text string    `json:"text"`
}

type Ticket struct {
	ID        string    `json:"id"`
	Repo      string    `json:"repo"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Status    string    `json:"status"`
	Parent    string    `json:"parent,omitempty"`
	DependsOn []string  `json:"dependsOn,omitempty"`
	By        string    `json:"by"`
	Created   time.Time `json:"created"`
	Updated   time.Time `json:"updated"`
	Comments  []Comment `json:"comments,omitempty"`
	Runs      []string  `json:"runs,omitempty"`
	// Attachments holds the metadata of the ticket's files; the bytes live in the
	// project's state directory, never in this document.
	Attachments []Attachment `json:"attachments,omitempty"`
	// MergePending marks a blocked ticket whose branch is committed and checked and only waits
	// for the merge into main.
	MergePending bool `json:"mergePending,omitempty"`
	// AutoPlan and AutoApprove are the ticket's automation settings. A record saved before
	// they existed reads back with both off; a subticket always keeps both off.
	AutoPlan    bool `json:"autoPlan"`
	AutoApprove bool `json:"autoApprove"`
	// Review marks the subticket an approved plan gets to review the work of the others.
	Review      bool `json:"review,omitempty"`
	ReviewRound int  `json:"reviewRound,omitempty"`
	// Merged is the merge commit that brought a done ticket's branch into main.
	Merged string `json:"merged,omitempty"`
}

// TicketTable is one project's saved tickets. Next survives a delete, so an id never comes back.
type TicketTable struct {
	Next    int      `json:"next"`
	Tickets []Ticket `json:"tickets"`
}

type TicketProgress struct{ Done, Total int }

type TicketView struct {
	Ticket
	Runnable bool
	Progress *TicketProgress
}

func validStatus(s string) bool {
	switch s {
	case TicketOpen, TicketPlanning, TicketReview, TicketReady, TicketRunning, TicketBlocked,
		TicketDone, TicketClosed:
		return true
	}
	return false
}

func findTicket(rows []Ticket, id string) int {
	return slices.IndexFunc(rows, func(t Ticket) bool { return t.ID == id })
}

func subtickets(rows []Ticket, id string) []Ticket {
	var out []Ticket
	for _, t := range rows {
		if t.Parent == id {
			out = append(out, t)
		}
	}
	return out
}

func personMove(from, to string) error {
	switch {
	case to == TicketClosed && from != TicketRunning && from != TicketPlanning && from != TicketReview,
		from == TicketOpen && to == TicketReady,
		from == TicketReady && to == TicketOpen,
		from == TicketBlocked && (to == TicketOpen || to == TicketReady),
		from == TicketClosed && to == TicketOpen,
		(from == TicketReady || from == TicketBlocked) && to == TicketDone:
		return nil
	}
	return refuse("a ticket cannot move from %s to %s", from, to)
}

func derive(kids []Ticket) string {
	count := map[string]int{}
	for _, k := range kids {
		count[k.Status]++
	}
	switch {
	case count[TicketDone] == len(kids):
		return TicketDone
	case count[TicketClosed] == len(kids):
		return TicketClosed
	case count[TicketBlocked] > 0, count[TicketDone]+count[TicketClosed] == len(kids):
		// Done next to closed is a goal with a part left undone: a person reopens or deletes it.
		return TicketBlocked
	case count[TicketRunning] > 0:
		return TicketRunning
	case count[TicketReady] > 0:
		return TicketReady
	}
	return TicketOpen
}

// checkDeps validates the tickets t would wait for and returns them without duplicates.
func checkDeps(rows []Ticket, t Ticket, deps []string) ([]string, error) {
	var out []string
	for _, d := range deps {
		switch i := findTicket(rows, d); {
		case d == t.ID:
			return nil, refuse("%s cannot wait for itself", d)
		case i < 0:
			return nil, refuse("%s does not exist", d)
		case d == t.Parent:
			return nil, refuse("%s cannot wait for its own parent %s", t.ID, d)
		case rows[i].Parent == t.ID:
			return nil, refuse("%s cannot wait for its own subticket %s", t.ID, d)
		case rows[i].Review:
			return nil, refuse("%s is a review; nothing waits for it", d)
		case isDraft(rows, rows[i]) && rows[i].Parent != t.Parent:
			return nil, refuse("%s is a draft of %s's plan", d, rows[i].Parent)
		}
		if slices.Contains(out, d) {
			continue
		}
		// A parent's dependencies also hold its subtickets back, so a wait back to one of them is a cycle too.
		for _, target := range append([]Ticket{t}, subtickets(rows, t.ID)...) {
			if path := waitPath(rows, d, target.ID, map[string]bool{}); path != nil {
				return nil, refuse("that makes a cycle: %s -> %s", t.ID, strings.Join(path, " -> "))
			}
		}
		out = append(out, d)
	}
	return out, nil
}

// waitsOn is what t waits for: its own dependencies and those of its parent.
func waitsOn(rows []Ticket, t Ticket) []string {
	out := slices.Clone(t.DependsOn)
	if p := findTicket(rows, t.Parent); p >= 0 {
		out = append(out, rows[p].DependsOn...)
	}
	return out
}

// waitPath is the chain of waits from one ticket to another, or nil when there is none.
// A parent waits for its subtickets, and a subticket for its parent's dependencies.
func waitPath(rows []Ticket, from, to string, seen map[string]bool) []string {
	if from == to {
		return []string{to}
	}
	if seen[from] {
		return nil
	}
	seen[from] = true
	i := findTicket(rows, from)
	if i < 0 {
		return nil
	}
	edges := waitsOn(rows, rows[i])
	for _, k := range subtickets(rows, from) {
		edges = append(edges, k.ID)
	}
	for _, next := range edges {
		if rest := waitPath(rows, next, to, seen); rest != nil {
			return append([]string{from}, rest...)
		}
	}
	return nil
}

func ticketView(rows []Ticket, t Ticket) TicketView {
	v := TicketView{Ticket: t}
	if kids := subtickets(rows, t.ID); len(kids) > 0 {
		done := 0
		for _, k := range kids {
			if k.Status == TicketDone {
				done++
			}
		}
		v.Progress = &TicketProgress{Done: done, Total: len(kids)}
		return v
	}
	if t.Status != TicketReady {
		return v
	}
	for _, d := range waitsOn(rows, t) {
		i := findTicket(rows, d)
		finished := i >= 0 && (rows[i].Status == TicketDone || t.Review && rows[i].Status == TicketClosed)
		if !finished {
			return v
		}
	}
	v.Runnable = true
	return v
}

// reviewOf is the index of parent's review subticket, or -1.
func reviewOf(rows []Ticket, parent string) int {
	return slices.IndexFunc(rows, func(t Ticket) bool { return t.Review && t.Parent == parent })
}

// isDraft says whether t is a subticket of a plan in progress or in review.
func isDraft(rows []Ticket, t Ticket) bool {
	i := findTicket(rows, t.Parent)
	return i >= 0 && (rows[i].Status == TicketPlanning || rows[i].Status == TicketReview)
}

// planLock says whether run ("" for a person) may add, delete or relink a subticket of parent.
// While parent is planning only its planner run may; a planner run touches nothing else.
func planLock(rows []Ticket, parent, run string) error {
	i := findTicket(rows, parent)
	planning := i >= 0 && rows[i].Status == TicketPlanning
	switch {
	case run == "" && planning:
		return refuse("%s is being planned", parent)
	case run == "":
		return nil
	case i < 0:
		return refuse("%s only changes the subtickets of the ticket it plans", run)
	case !lastRun(rows[i], run):
		return refuse("%s does not plan %s", run, parent)
	case !planning:
		return refuse("%s is %s, not planning", parent, rows[i].Status)
	}
	return nil
}

// autoPlanWaits says whether t is an open top-level ticket that auto-plans and has never been
// planned: the dispatcher starts its plan once, when a slot frees. A rejected plan keeps its
// run history, so it waits for a person instead.
func autoPlanWaits(t Ticket, hasKids bool) bool {
	return t.AutoPlan && t.Parent == "" && t.Status == TicketOpen && !hasKids && len(t.Runs) == 0
}

// plannable refuses a ticket a planner cannot take: only an open top-level ticket without
// subtickets is planned.
func plannable(t Ticket, hasKids bool) error {
	switch {
	case t.Parent != "":
		return refuse("%s is a subticket; only a top-level ticket is planned", t.ID)
	case t.Status != TicketOpen:
		return refuse("%s is %s, not open", t.ID, t.Status)
	case hasKids:
		return refuse("%s already has subtickets", t.ID)
	}
	return nil
}
