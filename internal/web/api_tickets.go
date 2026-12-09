package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

// The tickets API: a project's tickets, their subtickets and dependencies. Every rule lives
// behind the seam; a refused rule comes back as a Conflict carrying the sentence to show.

type TicketsBackend interface {
	Tickets(ctx context.Context, project string) ([]Ticket, error)
	Ticket(ctx context.Context, project, id string) (Ticket, error)
	CreateTicket(ctx context.Context, project string, req NewTicket) (Ticket, error)
	UpdateTicket(ctx context.Context, project, id string, req TicketPatch) (Ticket, error)
	CommentTicket(ctx context.Context, project, id, text string) (Ticket, error)
	DeleteTicket(ctx context.Context, project, id string) error
	RunTicket(ctx context.Context, project, id string) (Run, error)
	MergeTicket(ctx context.Context, project, id string) (Ticket, error)
	PlanTicket(ctx context.Context, project, id string) (Run, error)
	ApproveTicket(ctx context.Context, project, id string) (Ticket, error)
	RejectTicket(ctx context.Context, project, id, reason string) (Ticket, error)
	ReviseTicket(ctx context.Context, project, id, text string) (Ticket, error)
	Worktrees(ctx context.Context, project string) ([]Worktree, error)
	DiscardWorktree(ctx context.Context, project, name string) error
	ReadAttachment(ctx context.Context, project, id, aid string) (Attachment, error)
	// AddAttachment stores files on a ticket the project already holds and
	// returns their metadata. A refusal is a *Refusal; ErrNoTicket for an
	// unknown ticket. The bytes land only after the ticket exists, so a
	// refused create never keeps its files. The multipart create takes the
	// ticket back with DeleteTicket when this fails, so a ticket whose files
	// never landed never reaches the queue.
	AddAttachment(ctx context.Context, project, id string, files []NewAttachment) ([]TicketAttachment, error)
}

// NewAttachment is one file a caller hands to a ticket. Name is for display
// only; the bytes are stored under an opaque id.
type NewAttachment struct {
	Name string
	Data []byte
}

type Ticket struct {
	ID           string          `json:"id"`
	Repo         string          `json:"repo"`
	Title        string          `json:"title"`
	Body         string          `json:"body"`
	Status       string          `json:"status"`
	Parent       string          `json:"parent,omitempty"`
	DependsOn    []string        `json:"dependsOn"`
	By           string          `json:"by"`
	Created      time.Time       `json:"created,omitzero"`
	Updated      time.Time       `json:"updated,omitzero"`
	Comments     []TicketComment `json:"comments"`
	Runs         []string        `json:"runs"`
	Runnable     bool            `json:"runnable"`
	Progress     *TicketProgress `json:"progress,omitempty"`
	MergePending bool            `json:"mergePending,omitempty"`
	// Attachments lists the ticket's files by metadata only; the bytes are
	// fetched from the attachments route, never carried in this document.
	Attachments []TicketAttachment `json:"attachments"`
	// AutoPlan and AutoApprove are the ticket's automation settings; a
	// subticket always carries both off.
	AutoPlan    bool `json:"autoPlan"`
	AutoApprove bool `json:"autoApprove"`
	// Review marks the subticket that reviews the work of the other subtickets.
	Review bool `json:"review,omitempty"`
}

// TicketAttachment is the metadata of one of a ticket's files. MediaType is
// what the bytes sniffed as, never what a name claimed.
type TicketAttachment struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	MediaType string `json:"mediaType"`
}

type TicketComment struct {
	At   time.Time `json:"at"`
	By   string    `json:"by"`
	Text string    `json:"text"`
}

type TicketProgress struct {
	Done  int `json:"done"`
	Total int `json:"total"`
}

type NewTicket struct {
	Repo      string   `json:"repo,omitempty"`
	Title     string   `json:"title"`
	Body      string   `json:"body,omitempty"`
	Parent    string   `json:"parent,omitempty"`
	DependsOn []string `json:"dependsOn,omitempty"`
	// AutoPlan and AutoApprove are the ticket's automation settings; absent
	// fields leave both off. A subticket saves with both off, and auto-approve
	// without auto-plan is refused.
	AutoPlan    bool `json:"autoPlan,omitempty"`
	AutoApprove bool `json:"autoApprove,omitempty"`
}

// Worktree is one aigem/<ticket> branch in a project's repository; state is running, kept or
// merged.
type Worktree struct {
	Repo   string `json:"repo"`
	Name   string `json:"name"`
	Path   string `json:"path,omitempty"`
	Ticket string `json:"ticket,omitempty"`
	Run    string `json:"run,omitempty"`
	State  string `json:"state"`
}

type TicketPatch struct {
	Status    *string   `json:"status,omitempty"`
	DependsOn *[]string `json:"dependsOn,omitempty"`
	// AutoApprove changes the auto-approve mark; absent leaves it as it is.
	// Turning it on needs the ticket to auto-plan.
	AutoApprove *bool `json:"autoApprove,omitempty"`
}

// Attachment is one file a ticket holds: its metadata plus the bytes, read by
// project, ticket and the attachment's opaque id.
type Attachment struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	MIME string `json:"mime"`
	Data []byte `json:"data"`
}

// ErrNoTicket is returned for a ticket id the project does not hold.
var ErrNoTicket = errors.New("web: no such ticket")

// ErrNoWorktree is returned for a worktree name the project does not hold.
var ErrNoWorktree = errors.New("web: no such worktree")

// ErrNoAttachment is returned for an attachment id the ticket does not hold.
var ErrNoAttachment = errors.New("web: no such attachment")

const (
	maxTicketBody   = 64 << 10
	maxCommentBytes = 16 << 10
	// The multipart create's limits, documented here because they are the
	// contract a client codes against: at most maxTicketFiles files, each at
	// most maxTicketFileBytes, and the whole request at most
	// maxTicketMultipartBytes (the ticket JSON included).
	maxTicketFiles         = 8
	maxTicketFileBytes     = 32 << 20
	maxTicketMultipartBody = (maxTicketFileBytes+1<<20)*maxTicketFiles + maxTicketBody + 1<<20
)

func (s *Server) handleTickets(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	items, err := b.Tickets(r.Context(), r.PathValue("id"))
	if err != nil {
		writeRunError(w, "listing tickets", err)
		return
	}
	status, parent := r.URL.Query().Get("status"), r.URL.Query().Get("parent")
	out := []Ticket{}
	for _, t := range items {
		if (status == "" || t.Status == status) && (parent == "" || t.Parent == parent) {
			out = append(out, t)
		}
	}
	writeJSON(w, out)
}

func (s *Server) handleTicket(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	t, err := b.Ticket(r.Context(), r.PathValue("id"), r.PathValue("tid"))
	if err != nil {
		writeRunError(w, "reading a ticket", err)
		return
	}
	writeJSON(w, t)
}

func (s *Server) handleCreateTicket(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		s.createTicketMultipart(w, r, b)
		return
	}
	var req NewTicket
	if err := decodeJSONLimit(w, r, &req, maxTicketBody); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		http.Error(w, "title is required", http.StatusBadRequest)
		return
	}
	t, err := b.CreateTicket(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeRunError(w, "creating a ticket", err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, t)
}

// createTicketMultipart takes the same NewTicket as a "ticket" form field
// (JSON, at most maxTicketBody) plus repeated "files" fields of raw bytes.
// The files are spooled to temp files as they arrive so a large upload never
// sits whole in memory, and every temp file is removed when the request ends
// - success or failure - because the bytes are copied into the backend's own
// store before the response goes out.
func (s *Server) createTicketMultipart(w http.ResponseWriter, r *http.Request, b TicketsBackend) {
	r.Body = http.MaxBytesReader(w, r.Body, maxTicketMultipartBody)
	if err := r.ParseMultipartForm(maxTicketBody); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	var req NewTicket
	ticketField := r.MultipartForm.Value["ticket"]
	if len(ticketField) != 1 {
		http.Error(w, "bad request: the form needs one ticket field", http.StatusBadRequest)
		return
	}
	if len(ticketField[0]) > maxTicketBody {
		http.Error(w, "bad request: the ticket field is at most 64 KiB", http.StatusBadRequest)
		return
	}
	dec := json.NewDecoder(strings.NewReader(ticketField[0]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		http.Error(w, "title is required", http.StatusBadRequest)
		return
	}
	names := r.MultipartForm.File["files"]
	if len(names) > maxTicketFiles {
		http.Error(w, "a ticket holds at most 8 files", http.StatusBadRequest)
		return
	}
	files := make([]NewAttachment, 0, len(names))
	for _, fh := range names {
		if fh.Size > maxTicketFileBytes {
			http.Error(w, "a file is at most 32 MiB", http.StatusBadRequest)
			return
		}
		data, err := readUpload(fh)
		if err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		files = append(files, NewAttachment{Name: fh.Filename, Data: data})
	}
	t, err := b.CreateTicket(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeRunError(w, "creating a ticket", err)
		return
	}
	// The files are stored before the response goes out, so the ticket a
	// page or the dispatcher reads back already carries them. When the write
	// fails the ticket is taken back, so a ticket whose files never landed
	// does not stay in the queue. The take-back is best effort: a ticket a
	// dispatcher already started cannot be deleted, and then the answer says
	// so rather than pretending the request left nothing behind.
	if len(files) > 0 {
		atts, err := b.AddAttachment(r.Context(), r.PathValue("id"), t.ID, files)
		if err != nil {
			if derr := b.DeleteTicket(r.Context(), r.PathValue("id"), t.ID); derr != nil {
				slog.Error("a ticket whose files failed to store could not be removed",
					"project", r.PathValue("id"), "ticket", t.ID, "fileErr", err, "deleteErr", derr)
				http.Error(w, fmt.Sprintf(
					"the files could not be stored (%v) and the ticket %s stayed and can be deleted by hand",
					err, t.ID), http.StatusInternalServerError)
				return
			}
			writeRunError(w, "storing the files of a ticket", err)
			return
		}
		t.Attachments = atts
	}
	writeJSONStatus(w, http.StatusCreated, t)
}

// readUpload copies one uploaded part's bytes. The part is already on disk
// past ParseMultipartForm's threshold, so this is a plain read of a file the
// multipart parser owns and will remove.
func readUpload(fh *multipart.FileHeader) ([]byte, error) {
	f, err := fh.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxTicketFileBytes+1))
}

func (s *Server) handleUpdateTicket(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	var req TicketPatch
	if err := decodeJSON(w, r, &req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	t, err := b.UpdateTicket(r.Context(), r.PathValue("id"), r.PathValue("tid"), req)
	if err != nil {
		writeRunError(w, "changing a ticket", err)
		return
	}
	writeJSON(w, t)
}

func (s *Server) handleCommentTicket(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := decodeJSONLimit(w, r, &req, maxCommentBytes+1<<10); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Text) > maxCommentBytes {
		http.Error(w, "a comment is at most 16 KiB", http.StatusBadRequest)
		return
	}
	t, err := b.CommentTicket(r.Context(), r.PathValue("id"), r.PathValue("tid"), req.Text)
	if err != nil {
		writeRunError(w, "commenting on a ticket", err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, t)
}

func (s *Server) handleDeleteTicket(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	if err := b.DeleteTicket(r.Context(), r.PathValue("id"), r.PathValue("tid")); err != nil {
		writeRunError(w, "deleting a ticket", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRunTicket(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	run, err := b.RunTicket(r.Context(), r.PathValue("id"), r.PathValue("tid"))
	if err != nil {
		writeRunError(w, "running a ticket", err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, run)
}

func (s *Server) handleMergeTicket(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	t, err := b.MergeTicket(r.Context(), r.PathValue("id"), r.PathValue("tid"))
	if err != nil {
		writeRunError(w, "merging a ticket", err)
		return
	}
	writeJSON(w, t)
}

func (s *Server) handleWorktrees(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	items, err := b.Worktrees(r.Context(), r.PathValue("id"))
	if err != nil {
		writeRunError(w, "listing worktrees", err)
		return
	}
	if items == nil {
		items = []Worktree{}
	}
	writeJSON(w, items)
}

func (s *Server) handleDiscardWorktree(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	if err := b.DiscardWorktree(r.Context(), r.PathValue("id"), r.PathValue("name")); err != nil {
		writeRunError(w, "discarding a worktree", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePlanTicket(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	v, err := b.PlanTicket(r.Context(), r.PathValue("id"), r.PathValue("tid"))
	if err != nil {
		writeRunError(w, "planning a ticket", err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, v)
}

func (s *Server) handleApproveTicket(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	v, err := b.ApproveTicket(r.Context(), r.PathValue("id"), r.PathValue("tid"))
	if err != nil {
		writeRunError(w, "approving a plan", err)
		return
	}
	writeJSON(w, v)
}

func (s *Server) handleRejectTicket(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := decodeJSONLimit(w, r, &req, maxCommentBytes+1<<10); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	switch {
	case strings.TrimSpace(req.Reason) == "":
		http.Error(w, "a reason is required", http.StatusBadRequest)
		return
	case len(req.Reason) > maxCommentBytes:
		http.Error(w, "a reason is at most 16 KiB", http.StatusBadRequest)
		return
	}
	v, err := b.RejectTicket(r.Context(), r.PathValue("id"), r.PathValue("tid"), req.Reason)
	if err != nil {
		writeRunError(w, "rejecting a plan", err)
		return
	}
	writeJSON(w, v)
}

func (s *Server) handleReviseTicket(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := decodeJSONLimit(w, r, &req, maxCommentBytes+1<<10); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	switch {
	case strings.TrimSpace(req.Text) == "":
		http.Error(w, "feedback is required", http.StatusBadRequest)
		return
	case len(req.Text) > maxCommentBytes:
		http.Error(w, "feedback is at most 16 KiB", http.StatusBadRequest)
		return
	}
	v, err := b.ReviseTicket(r.Context(), r.PathValue("id"), r.PathValue("tid"), req.Text)
	if err != nil {
		writeRunError(w, "revising a plan", err)
		return
	}
	writeJSON(w, v)
}

// inlineRasterTypes are the content types a browser may be shown inline: the
// raster images whose bytes cannot carry script. Everything else - text, SVG,
// anything unrecognised - is offered as a download instead, so a file that
// claims to be an image but is not never renders in the page's origin.
var inlineRasterTypes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/gif":  true,
	"image/webp": true,
}

// handleTicketAttachment serves one of a ticket's files. The attachment is
// found by the ticket it belongs to, so an id from another project or ticket
// is a 404 rather than another project's bytes.
func (s *Server) handleTicketAttachment(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[TicketsBackend](s, w, "tickets")
	if !ok {
		return
	}
	a, err := b.ReadAttachment(r.Context(), r.PathValue("id"), r.PathValue("tid"), r.PathValue("aid"))
	if err != nil {
		writeRunError(w, "reading an attachment", err)
		return
	}
	// The type is what the bytes sniffed as, never what a name claimed; the
	// global nosniff header then stops a browser from second-guessing it.
	mediaType := http.DetectContentType(a.Data)
	if mediaType == "text/plain; charset=utf-8" && a.MIME != "" {
		mediaType = a.MIME
	}
	if inlineRasterTypes[mediaType] {
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Content-Disposition", "inline; "+safeContentDispositionName(a.Name))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(a.Data)
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Content-Disposition", "attachment; "+safeContentDispositionName(a.Name))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(a.Data)
}

// safeContentDispositionName renders one filename into a Content-Disposition
// header: the display name is quoted and stripped of anything that could end
// the quote or the header, and a name that is empty or unsafe falls back to
// "download".
func safeContentDispositionName(name string) string {
	var b strings.Builder
	for _, c := range name {
		switch {
		case c >= 0x20 && c <= 0x7e && c != '"' && c != '\\':
			b.WriteRune(c)
		}
	}
	clean := strings.TrimSpace(b.String())
	if clean == "" {
		return `filename="download"`
	}
	return `filename="` + clean + `"`
}
