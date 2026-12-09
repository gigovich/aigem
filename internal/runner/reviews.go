package runner

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxReviewRounds is how many rounds of fixes a review may ask for before a person decides.
const maxReviewRounds = 3

const reviewBody = `Review the work of this ticket's other subtickets once they are done. The planner model
looks at the changes and reviews them itself or hands them to the implementer model. Problems
become fix subtickets, and the review runs again once they are done. Only the planner model
closes the review.`

// joinReview makes the review r wait for id too; a done review is reviewed again.
func joinReview(r *Ticket, id string, now time.Time) {
	if !slices.Contains(r.DependsOn, id) {
		r.DependsOn = append(r.DependsOn, id)
	}
	if r.Status == TicketDone {
		r.Status = TicketReady
	}
	r.Updated = now
}

// reviewing finds the review id that run drives.
func reviewing(rows []Ticket, id, run string) (int, error) {
	i := findTicket(rows, id)
	switch {
	case i < 0:
		return -1, ErrNoTicket
	case !rows[i].Review:
		return -1, refuse("%s is not a review", id)
	case !lastRun(rows[i], run):
		return -1, refuse("%s is driven by another run", id)
	case rows[i].Status != TicketRunning:
		return -1, refuse("%s is %s, not running", id, rows[i].Status)
	}
	return i, nil
}

// AddFix files a ready fix subticket beside the review run drives, and the review waits for it.
func (t *Tickets) AddFix(project, review, run string, n NewTicket) (TicketView, error) {
	title := strings.TrimSpace(n.Title)
	if title == "" {
		return TicketView{}, refuse("a ticket needs a title")
	}
	views, err := t.change(project, func(tab *TicketTable) ([]string, error) {
		r, err := reviewing(tab.Tickets, review, run)
		if err != nil {
			return nil, err
		}
		if tab.Tickets[r].ReviewRound >= maxReviewRounds {
			return nil, refuse("%s has had %d rounds of fixes; a person decides now", review, maxReviewRounds)
		}
		now := t.now()
		tab.Next++
		fix := Ticket{
			ID: ticketIDPrefix + strconv.Itoa(tab.Next), Repo: n.Repo, Title: title, Body: n.Body,
			Status: TicketReady, Parent: tab.Tickets[r].Parent, By: "run " + run, Created: now, Updated: now,
		}
		deps, err := checkDeps(append(tab.Tickets, fix), fix, n.DependsOn)
		if err != nil {
			return nil, err
		}
		fix.DependsOn = deps
		tab.Tickets = append(tab.Tickets, fix)
		joinReview(&tab.Tickets[r], fix.ID, now)
		return []string{fix.ID, review}, nil
	})
	if err != nil {
		return TicketView{}, err
	}
	return views[0], nil
}

// Fixes counts the fix subtickets run filed.
func (t *Tickets) Fixes(project, run string) int {
	views, err := t.List(project)
	if err != nil {
		return 0
	}
	by := "run " + run
	n := 0
	for _, v := range views {
		if v.By == by {
			n++
		}
	}
	return n
}

// ReviewFixes ends a round that asked for fixes: the review waits for them and counts the round.
func (t *Tickets) ReviewFixes(project, id, run, summary string) (TicketView, error) {
	return t.endReview(project, id, run, summary, func(r *Ticket, _ []Ticket) {
		r.Status = TicketReady
		r.ReviewRound++
	})
}

// ReviewApprove closes the review run drives. One that waits for a subticket added meanwhile
// is left ready to review it.
func (t *Tickets) ReviewApprove(project, id, run, summary string) (TicketView, error) {
	return t.endReview(project, id, run, summary, func(r *Ticket, rows []Ticket) {
		r.Status = TicketReady
		if ticketView(rows, *r).Runnable {
			r.Status = TicketDone
		}
	})
}

func (t *Tickets) endReview(project, id, run, summary string, move func(*Ticket, []Ticket)) (TicketView, error) {
	summary = clipRunComment(summary)
	views, err := t.change(project, func(tab *TicketTable) ([]string, error) {
		i, err := reviewing(tab.Tickets, id, run)
		if err != nil {
			return nil, err
		}
		now := t.now()
		r := &tab.Tickets[i]
		move(r, tab.Tickets)
		r.Updated = now
		if summary != "" {
			r.Comments = append(r.Comments, Comment{At: now, By: "aigem", Text: summary})
		}
		return []string{id}, nil
	})
	if err != nil {
		return TicketView{}, err
	}
	return views[0], nil
}

// Handover passes the review from run from to run to; the review stays running.
func (t *Tickets) Handover(project, id, from, to string) (TicketView, error) {
	views, err := t.change(project, func(tab *TicketTable) ([]string, error) {
		i, err := reviewing(tab.Tickets, id, from)
		if err != nil {
			return nil, err
		}
		tab.Tickets[i].Runs = append(tab.Tickets[i].Runs, to)
		tab.Tickets[i].Updated = t.now()
		return []string{id}, nil
	})
	if err != nil {
		return TicketView{}, err
	}
	return views[0], nil
}
