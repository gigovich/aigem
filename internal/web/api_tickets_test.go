package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// pngBytes is a real 1x1 PNG, so the sniffed type is image/png and not a
// claim from a name.
func pngBytes() []byte {
	data, err := base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	if err != nil {
		panic(err)
	}
	return data
}

// ticketsBackend is a fake that records what the handlers passed and answers from a slice.
type ticketsBackend struct {
	*projectsBackend
	tmu     sync.Mutex
	tickets []Ticket
	patched TicketPatch
	decided string
	// failFiles makes AddAttachment fail, and failDelete makes the rollback's
	// DeleteTicket fail too - the case where a dispatcher already took the
	// ticket and it cannot be removed.
	failFiles  bool
	failDelete bool
}

func (b *ticketsBackend) Tickets(_ context.Context, project string) ([]Ticket, error) {
	if project != "PRJ-1" {
		return nil, ErrNoProject
	}
	b.tmu.Lock()
	defer b.tmu.Unlock()
	return b.tickets, nil
}

func (b *ticketsBackend) Ticket(_ context.Context, project, id string) (Ticket, error) {
	if project != "PRJ-1" {
		return Ticket{}, ErrNoProject
	}
	b.tmu.Lock()
	defer b.tmu.Unlock()
	for _, t := range b.tickets {
		if t.ID == id {
			return t, nil
		}
	}
	return Ticket{}, ErrNoTicket
}

func (b *ticketsBackend) CreateTicket(_ context.Context, project string, req NewTicket) (Ticket, error) {
	if project != "PRJ-1" {
		return Ticket{}, ErrNoProject
	}
	if req.Parent == "TCK-2" {
		return Ticket{}, Conflict("TCK-2 is a subticket and cannot have subtickets")
	}
	b.tmu.Lock()
	t := Ticket{ID: "TCK-9", Title: req.Title, Status: "open", By: "you", DependsOn: req.DependsOn,
		Attachments: []TicketAttachment{}, AutoPlan: req.AutoPlan, AutoApprove: req.AutoApprove}
	b.tickets = append(b.tickets, t)
	b.tmu.Unlock()
	return t, nil
}

func (b *ticketsBackend) UpdateTicket(_ context.Context, project, id string, req TicketPatch) (Ticket, error) {
	b.tmu.Lock()
	b.patched = req
	b.tmu.Unlock()
	return Ticket{ID: id, Status: "ready"}, nil
}

func (b *ticketsBackend) CommentTicket(_ context.Context, project, id, text string) (Ticket, error) {
	return Ticket{ID: id, Comments: []TicketComment{{By: "you", Text: text}}}, nil
}

func (b *ticketsBackend) DeleteTicket(_ context.Context, project, id string) error {
	b.tmu.Lock()
	defer b.tmu.Unlock()
	if b.failDelete {
		return Conflict(id + " is running; it cannot be deleted now")
	}
	if id == "TCK-1" {
		return Conflict("TCK-1 has subtickets; close it instead")
	}
	for i, t := range b.tickets {
		if t.ID == id {
			b.tickets = append(b.tickets[:i], b.tickets[i+1:]...)
			break
		}
	}
	return nil
}

func newTicketsServer(t *testing.T) (*Server, *ticketsBackend) {
	t.Helper()
	_, pb := newProjectsServer(t)
	b := &ticketsBackend{projectsBackend: pb, tickets: []Ticket{
		{ID: "TCK-1", Title: "goal", Status: "ready", Progress: &TicketProgress{Done: 0, Total: 1},
			Attachments: []TicketAttachment{
				{ID: "att-1", Name: "f.txt", Size: 4, MediaType: "text/plain"},
				{ID: "att-png", Name: "pic.png", Size: 8, MediaType: "image/png"},
			}},
		{ID: "TCK-2", Title: "kid", Status: "ready", Parent: "TCK-1", Runnable: true,
			Attachments: []TicketAttachment{}},
		{ID: "TCK-3", Title: "done", Status: "done", Attachments: []TicketAttachment{}},
	}}
	return newTestServer(t, Config{Backend: b}), b
}

func TestTheTicketRoutesAnswerAndFilter(t *testing.T) {
	srv, b := newTicketsServer(t)
	_, meta := getMeta(t, srv)
	if !meta.Features["tickets"] {
		t.Error("the feature map does not name tickets")
	}

	all := decode[[]Ticket](t, api(t, srv, http.MethodGet, "/api/projects/PRJ-1/tickets", ""))
	if len(all) != 3 || !all[1].Runnable || all[0].Progress.Total != 1 {
		t.Fatalf("list = %+v", all)
	}
	ready := decode[[]Ticket](t, api(t, srv, http.MethodGet, "/api/projects/PRJ-1/tickets?status=ready", ""))
	if len(ready) != 2 {
		t.Errorf("?status=ready = %d tickets, want 2", len(ready))
	}
	kids := decode[[]Ticket](t, api(t, srv, http.MethodGet, "/api/projects/PRJ-1/tickets?parent=TCK-1", ""))
	if len(kids) != 1 || kids[0].ID != "TCK-2" {
		t.Errorf("?parent=TCK-1 = %+v", kids)
	}
	if res := api(t, srv, http.MethodGet, "/api/projects/PRJ-9/tickets", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("unknown project = %d, want 404", res.StatusCode)
	}
	res := api(t, srv, http.MethodGet, "/api/projects/PRJ-1/tickets/TCK-7", "")
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("unknown ticket = %d, want 404", res.StatusCode)
	}

	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets", `{"title":"new","dependsOn":["TCK-3"]}`)
	if res.StatusCode != http.StatusCreated || decode[Ticket](t, res).ID != "TCK-9" {
		t.Errorf("create = %d", res.StatusCode)
	}
	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets", `{"title":"  "}`)
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(readBody(t, res), "title is required") {
		t.Errorf("empty title = %d, want 400", res.StatusCode)
	}
	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets", `{"title":"x","parent":"TCK-2"}`)
	if res.StatusCode != http.StatusConflict || !strings.Contains(readBody(t, res), "cannot have subtickets") {
		t.Errorf("a refused rule = %d, want 409 with the sentence", res.StatusCode)
	}
	big := strings.Repeat("a", 70<<10)
	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets", `{"title":"x","body":"`+big+`"}`)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("a 70 KiB body = %d, want 400", res.StatusCode)
	}

	res = api(t, srv, http.MethodPatch, "/api/projects/PRJ-1/tickets/TCK-2", `{"status":"ready","dependsOn":[]}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("patch = %d", res.StatusCode)
	}
	b.tmu.Lock()
	if b.patched.Status == nil || *b.patched.Status != "ready" || b.patched.DependsOn == nil {
		t.Errorf("patched = %+v, want status and an empty dependsOn passed through", b.patched)
	}
	b.tmu.Unlock()
	res = api(t, srv, http.MethodPatch, "/api/projects/PRJ-1/tickets/TCK-2", `{"title":"renamed"}`)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("patching the title = %d, want 400 (not editable in part 1)", res.StatusCode)
	}

	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets/TCK-2/comments", `{"text":"hi"}`)
	if res.StatusCode != http.StatusCreated {
		t.Errorf("comment = %d, want 201", res.StatusCode)
	}
	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets/TCK-2/comments",
		`{"text":"`+strings.Repeat("a", 17<<10)+`"}`)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("a 17 KiB comment = %d, want 400", res.StatusCode)
	}

	res = api(t, srv, http.MethodDelete, "/api/projects/PRJ-1/tickets/TCK-3", "")
	if res.StatusCode != http.StatusNoContent {
		t.Errorf("delete = %d, want 204", res.StatusCode)
	}
	res = api(t, srv, http.MethodDelete, "/api/projects/PRJ-1/tickets/TCK-1", "")
	if res.StatusCode != http.StatusConflict {
		t.Errorf("delete refused = %d, want 409", res.StatusCode)
	}
}

func TestTheTicketRoutesRefuseOtherMethodsAndNeedTheFeature(t *testing.T) {
	srv, _ := newTicketsServer(t)
	for path, method := range map[string]string{
		"/api/projects/PRJ-1/tickets":                http.MethodPut,
		"/api/projects/PRJ-1/tickets/TCK-1":          http.MethodPost,
		"/api/projects/PRJ-1/tickets/TCK-1/comments": http.MethodGet,
	} {
		if res := api(t, srv, method, path, ""); res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", method, path, res.StatusCode)
		}
	}
	projectsOnly, _ := newProjectsServer(t)
	res := api(t, projectsOnly, http.MethodGet, "/api/projects/PRJ-1/tickets", "")
	if res.StatusCode != http.StatusNotImplemented {
		t.Errorf("a backend without the seam = %d, want 501", res.StatusCode)
	}
}

func (b *ticketsBackend) RunTicket(_ context.Context, project, id string) (Run, error) {
	switch id {
	case "TCK-3":
		return Run{}, Conflict("TCK-3 is not runnable")
	case "TCK-7":
		return Run{}, ErrNoTicket
	}
	return Run{ID: "RUN-5", Mode: "autonomous", TicketID: id, Status: "open", Live: true}, nil
}

func (b *ticketsBackend) MergeTicket(_ context.Context, project, id string) (Ticket, error) {
	if id == "TCK-1" {
		return Ticket{}, Conflict("the main checkout has uncommitted changes")
	}
	return Ticket{ID: id, Status: "done"}, nil
}

func (b *ticketsBackend) Worktrees(_ context.Context, project string) ([]Worktree, error) {
	if project != "PRJ-1" {
		return nil, ErrNoProject
	}
	return nil, nil
}

func (b *ticketsBackend) DiscardWorktree(_ context.Context, project, name string) error {
	switch name {
	case "TCK-2":
		return Conflict("TCK-2 is worked on by the live run RUN-5; stop it first")
	case "TCK-9":
		return ErrNoWorktree
	}
	return nil
}

func TestTheTicketRunRoutesAnswerAndRefuse(t *testing.T) {
	srv, _ := newTicketsServer(t)
	res := api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets/TCK-2/run", "")
	if res.StatusCode != http.StatusCreated || decode[Run](t, res).TicketID != "TCK-2" {
		t.Errorf("run = %d", res.StatusCode)
	}
	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets/TCK-3/run", "")
	if res.StatusCode != http.StatusConflict || !strings.Contains(readBody(t, res), "not runnable") {
		t.Errorf("a refused run = %d, want 409 with the sentence", res.StatusCode)
	}
	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets/TCK-7/run", "")
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("unknown ticket = %d, want 404", res.StatusCode)
	}
	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets/TCK-2/merge", "")
	if res.StatusCode != http.StatusOK || decode[Ticket](t, res).Status != "done" {
		t.Errorf("merge = %d", res.StatusCode)
	}
	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets/TCK-1/merge", "")
	if res.StatusCode != http.StatusConflict || !strings.Contains(readBody(t, res), "uncommitted changes") {
		t.Errorf("a refused merge = %d, want 409", res.StatusCode)
	}
	res = api(t, srv, http.MethodGet, "/api/projects/PRJ-1/worktrees", "")
	if body := strings.TrimSpace(readBody(t, res)); res.StatusCode != http.StatusOK || body != "[]" {
		t.Errorf("worktrees = %d %s, want 200 []", res.StatusCode, body)
	}
	if res := api(t, srv, http.MethodGet, "/api/projects/PRJ-9/worktrees", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("unknown project = %d, want 404", res.StatusCode)
	}
	for name, want := range map[string]int{
		"TCK-1": http.StatusNoContent, "TCK-2": http.StatusConflict, "TCK-9": http.StatusNotFound,
	} {
		if res := api(t, srv, http.MethodDelete, "/api/projects/PRJ-1/worktrees/"+name, ""); res.StatusCode != want {
			t.Errorf("discard %s = %d, want %d", name, res.StatusCode, want)
		}
	}
	for path, method := range map[string]string{
		"/api/projects/PRJ-1/tickets/TCK-2/run":   http.MethodGet,
		"/api/projects/PRJ-1/tickets/TCK-2/merge": http.MethodGet,
		"/api/projects/PRJ-1/worktrees":           http.MethodPost,
		"/api/projects/PRJ-1/worktrees/TCK-1":     http.MethodGet,
	} {
		if res := api(t, srv, method, path, ""); res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", method, path, res.StatusCode)
		}
	}
}

func (b *ticketsBackend) PlanTicket(_ context.Context, project, id string) (Run, error) {
	if id == "TCK-2" {
		return Run{}, Conflict("TCK-2 is a subticket; only a top-level ticket is planned")
	}
	return Run{ID: "RUN-6", Mode: "autonomous", TicketID: id, Status: "open", Live: true}, nil
}

func (b *ticketsBackend) ApproveTicket(_ context.Context, project, id string) (Ticket, error) {
	if id == "TCK-3" {
		return Ticket{}, Conflict("TCK-3 is done, not in review")
	}
	return Ticket{ID: id, Status: "ready"}, nil
}

func (b *ticketsBackend) RejectTicket(_ context.Context, project, id, reason string) (Ticket, error) {
	if id == "TCK-3" {
		return Ticket{}, Conflict("TCK-3 is done, not in review")
	}
	b.tmu.Lock()
	b.decided = reason
	b.tmu.Unlock()
	return Ticket{ID: id, Status: "open"}, nil
}

func (b *ticketsBackend) ReviseTicket(_ context.Context, project, id, text string) (Ticket, error) {
	b.tmu.Lock()
	b.decided = text
	b.tmu.Unlock()
	return Ticket{ID: id, Status: "planning"}, nil
}

func (b *ticketsBackend) ReadAttachment(_ context.Context, project, id, aid string) (Attachment, error) {
	if project != "PRJ-1" {
		return Attachment{}, ErrNoProject
	}
	b.tmu.Lock()
	defer b.tmu.Unlock()
	for _, t := range b.tickets {
		if t.ID != id {
			continue
		}
		for _, a := range t.Attachments {
			if a.ID != aid {
				continue
			}
			switch a.ID {
			case "att-1":
				return Attachment{ID: aid, Name: a.Name, Size: a.Size, MIME: a.MediaType, Data: []byte("data")}, nil
			case "att-png":
				return Attachment{ID: aid, Name: a.Name, Size: a.Size, MIME: a.MediaType, Data: pngBytes()}, nil
			}
		}
	}
	return Attachment{}, ErrNoAttachment
}

func (b *ticketsBackend) AddAttachment(_ context.Context, project, id string, files []NewAttachment) ([]TicketAttachment, error) {
	if project != "PRJ-1" {
		return nil, ErrNoProject
	}
	b.tmu.Lock()
	defer b.tmu.Unlock()
	if b.failFiles {
		return nil, errors.New("the disk is full")
	}
	for i := range b.tickets {
		if b.tickets[i].ID != id {
			continue
		}
		for _, f := range files {
			b.tickets[i].Attachments = append(b.tickets[i].Attachments, TicketAttachment{
				ID:   fmt.Sprintf("att-%d", len(b.tickets[i].Attachments)+1),
				Name: f.Name, Size: int64(len(f.Data)),
				MediaType: http.DetectContentType(f.Data),
			})
		}
		return b.tickets[i].Attachments, nil
	}
	return nil, ErrNoTicket
}

func (b *ticketsBackend) lastDecided() string {
	b.tmu.Lock()
	defer b.tmu.Unlock()
	return b.decided
}

func TestThePlanRoutesAnswerAndRefuse(t *testing.T) {
	srv, b := newTicketsServer(t)
	base := "/api/projects/PRJ-1/tickets/"
	res := api(t, srv, http.MethodPost, base+"TCK-1/plan", "")
	if res.StatusCode != http.StatusCreated || decode[Run](t, res).TicketID != "TCK-1" {
		t.Errorf("plan = %d", res.StatusCode)
	}
	res = api(t, srv, http.MethodPost, base+"TCK-2/plan", "")
	if res.StatusCode != http.StatusConflict || !strings.Contains(readBody(t, res), "only a top-level ticket") {
		t.Errorf("a refused plan = %d, want 409 with the sentence", res.StatusCode)
	}
	res = api(t, srv, http.MethodPost, base+"TCK-1/approve", "")
	if res.StatusCode != http.StatusOK || decode[Ticket](t, res).Status != "ready" {
		t.Errorf("approve = %d", res.StatusCode)
	}
	if res := api(t, srv, http.MethodPost, base+"TCK-3/approve", ""); res.StatusCode != http.StatusConflict {
		t.Errorf("a refused approve = %d, want 409", res.StatusCode)
	}
	res = api(t, srv, http.MethodPost, base+"TCK-1/reject", `{"reason":"too big"}`)
	if res.StatusCode != http.StatusOK || b.lastDecided() != "too big" {
		t.Errorf("reject = %d, reason %q", res.StatusCode, b.lastDecided())
	}
	res = api(t, srv, http.MethodPost, base+"TCK-3/reject", `{"reason":"late"}`)
	if res.StatusCode != http.StatusConflict || !strings.Contains(readBody(t, res), "not in review") {
		t.Errorf("a refused reject = %d, want 409 with the sentence", res.StatusCode)
	}
	res = api(t, srv, http.MethodPost, base+"TCK-1/revise", `{"text":"split it"}`)
	if res.StatusCode != http.StatusOK || b.lastDecided() != "split it" {
		t.Errorf("revise = %d, text %q", res.StatusCode, b.lastDecided())
	}
	for _, c := range []struct{ path, body string }{
		{"TCK-1/reject", `{}`},
		{"TCK-1/revise", `{"text":"  "}`},
		{"TCK-1/reject", `{"reason":"x","why":"y"}`},
		{"TCK-1/revise", `{"text":"` + strings.Repeat("a", 16<<10+1) + `"}`},
	} {
		if res := api(t, srv, http.MethodPost, base+c.path, c.body); res.StatusCode != http.StatusBadRequest {
			t.Errorf("%s %.40s = %d, want 400", c.path, c.body, res.StatusCode)
		}
	}
	for _, p := range []string{"plan", "approve", "reject", "revise"} {
		if res := api(t, srv, http.MethodGet, base+"TCK-1/"+p, ""); res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("GET %s = %d, want 405", p, res.StatusCode)
		}
	}
}

// multipartCreate builds a multipart/form-data body: one "ticket" JSON field
// plus repeated "files" parts.
func multipartCreate(t *testing.T, ticket string, files map[string]string) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("ticket", ticket); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		fw, err := mw.CreateFormFile("files", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &body, mw.FormDataContentType()
}

func postMultipart(t *testing.T, srv *Server, path string, body *bytes.Buffer, contentType string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.Base()+strings.TrimPrefix(path, "/"), body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+srv.Token())
	req.Header.Set("Content-Type", contentType)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

func TestCreateTicketMultipartStoresFiles(t *testing.T) {
	srv, _ := newTicketsServer(t)
	body, ct := multipartCreate(t, `{"title":"with files"}`, map[string]string{
		"pic.png":  string(pngBytes()),
		"note.txt": "hello",
	})
	res := postMultipart(t, srv, "/api/projects/PRJ-1/tickets", body, ct)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("multipart create = %d %s, want 201", res.StatusCode, readBody(t, res))
	}
	got := decode[Ticket](t, res)
	if got.ID != "TCK-9" || len(got.Attachments) != 2 {
		t.Fatalf("created = %+v, want TCK-9 with two attachments", got)
	}
	var png, txt TicketAttachment
	for _, a := range got.Attachments {
		if a.Name == "pic.png" {
			png = a
		}
		if a.Name == "note.txt" {
			txt = a
		}
	}
	if png.MediaType != "image/png" || png.ID == "" || png.Size != int64(len(pngBytes())) {
		t.Errorf("png attachment = %+v", png)
	}
	if txt.MediaType != "text/plain; charset=utf-8" || txt.Size != 5 {
		t.Errorf("txt attachment = %+v", txt)
	}
}

func TestCreateTicketMultipartRefuses(t *testing.T) {
	srv, _ := newTicketsServer(t)
	// A missing ticket field.
	var body *bytes.Buffer
	var ct string
	var bodyBuf bytes.Buffer
	mw := multipart.NewWriter(&bodyBuf)
	fw, _ := mw.CreateFormFile("files", "a.txt")
	_, _ = fw.Write([]byte("x"))
	_ = mw.Close()
	ct = mw.FormDataContentType()
	body = &bodyBuf
	res := postMultipart(t, srv, "/api/projects/PRJ-1/tickets", body, ct)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("no ticket field = %d, want 400", res.StatusCode)
	}
	// A ticket field over 64 KiB.
	body, ct = multipartCreate(t, `{"title":"`+strings.Repeat("a", 70<<10)+`"}`, nil)
	res = postMultipart(t, srv, "/api/projects/PRJ-1/tickets", body, ct)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("a 70 KiB ticket field = %d, want 400", res.StatusCode)
	}
	// An unknown field in the ticket JSON is refused, as on the JSON route.
	body, ct = multipartCreate(t, `{"title":"x","nope":1}`, nil)
	res = postMultipart(t, srv, "/api/projects/PRJ-1/tickets", body, ct)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("an unknown ticket field = %d, want 400", res.StatusCode)
	}
	// An empty title is refused before anything is stored.
	body, ct = multipartCreate(t, `{"title":"  "}`, map[string]string{"a.txt": "x"})
	res = postMultipart(t, srv, "/api/projects/PRJ-1/tickets", body, ct)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("an empty title = %d, want 400", res.StatusCode)
	}
	// A refused rule still comes back as the rule's sentence.
	body, ct = multipartCreate(t, `{"title":"x","parent":"TCK-2"}`, map[string]string{"a.txt": "x"})
	res = postMultipart(t, srv, "/api/projects/PRJ-1/tickets", body, ct)
	if res.StatusCode != http.StatusConflict || !strings.Contains(readBody(t, res), "cannot have subtickets") {
		t.Errorf("a refused rule = %d, want 409 with the sentence", res.StatusCode)
	}
	// An unknown project is a 404.
	body, ct = multipartCreate(t, `{"title":"x"}`, map[string]string{"a.txt": "x"})
	res = postMultipart(t, srv, "/api/projects/PRJ-9/tickets", body, ct)
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("unknown project = %d, want 404", res.StatusCode)
	}
	// More files than the cap.
	files := map[string]string{}
	for i := 0; i <= maxTicketFiles; i++ {
		files[fmt.Sprintf("f%d.txt", i)] = "x"
	}
	body, ct = multipartCreate(t, `{"title":"x"}`, files)
	res = postMultipart(t, srv, "/api/projects/PRJ-1/tickets", body, ct)
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("over the file cap = %d, want 400", res.StatusCode)
	}
}

func TestTicketAttachmentServesBytesAndRefuses(t *testing.T) {
	srv, _ := newTicketsServer(t)
	res := api(t, srv, http.MethodGet, "/api/projects/PRJ-1/tickets/TCK-1/attachments/att-1", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("read = %d, want 200", res.StatusCode)
	}
	if got := readBody(t, res); got != "data" {
		t.Errorf("body = %q, want the stored bytes", got)
	}
	if got := res.Header.Get("Content-Disposition"); !strings.Contains(got, "attachment;") ||
		!strings.Contains(got, `filename="f.txt"`) {
		t.Errorf("Content-Disposition = %q, want a download with the name", got)
	}
	if got := res.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	// A raster image is served inline.
	res = api(t, srv, http.MethodGet, "/api/projects/PRJ-1/tickets/TCK-1/attachments/att-png", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("png read = %d, want 200", res.StatusCode)
	}
	if got := res.Header.Get("Content-Type"); got != "image/png" {
		t.Errorf("Content-Type = %q, want image/png", got)
	}
	if got := res.Header.Get("Content-Disposition"); !strings.Contains(got, "inline;") {
		t.Errorf("Content-Disposition = %q, want inline", got)
	}
	if got := readBody(t, res); got != string(pngBytes()) {
		t.Error("the png bytes did not come back whole")
	}
	// An attachment of another ticket, another project or no ticket at all.
	for _, path := range []string{
		"/api/projects/PRJ-1/tickets/TCK-2/attachments/att-1",
		"/api/projects/PRJ-9/tickets/TCK-1/attachments/att-1",
		"/api/projects/PRJ-1/tickets/TCK-9/attachments/att-1",
	} {
		if res := api(t, srv, http.MethodGet, path, ""); res.StatusCode != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, res.StatusCode)
		}
	}
	if res := api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets/TCK-1/attachments/att-1", ""); res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST attachment = %d, want 405", res.StatusCode)
	}
}

func TestTicketJSONCarriesAutomationSettings(t *testing.T) {
	srv, b := newTicketsServer(t)
	// The create passes the settings through and the answer carries them.
	res := api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets",
		`{"title":"auto","autoPlan":true,"autoApprove":true}`)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", res.StatusCode, readBody(t, res))
	}
	got := decode[Ticket](t, res)
	if !got.AutoPlan || !got.AutoApprove {
		t.Errorf("created = %+v, want both automation settings on", got)
	}
	// Absent fields leave both off, and the list and the card carry them too.
	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/tickets", `{"title":"plain"}`)
	plain := decode[Ticket](t, res)
	if plain.AutoPlan || plain.AutoApprove {
		t.Errorf("plain = %+v, want both off", plain)
	}
	all := decode[[]Ticket](t, api(t, srv, http.MethodGet, "/api/projects/PRJ-1/tickets", ""))
	var found, plainFound bool
	for _, tk := range all {
		switch tk.Title {
		case "auto":
			found = true
			if !tk.AutoPlan || !tk.AutoApprove {
				t.Errorf("listed auto = %+v, want the settings on", tk)
			}
		case "plain":
			plainFound = true
			if tk.AutoPlan || tk.AutoApprove {
				t.Errorf("listed plain = %+v, want both off", tk)
			}
		}
	}
	if !found || !plainFound {
		t.Errorf("list = %+v, want both created tickets", all)
	}
	// The patch carries autoApprove and nothing else of the new fields.
	res = api(t, srv, http.MethodPatch, "/api/projects/PRJ-1/tickets/TCK-9", `{"autoApprove":false}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("patch = %d %s", res.StatusCode, readBody(t, res))
	}
	b.tmu.Lock()
	patched := b.patched
	b.tmu.Unlock()
	if patched.AutoApprove == nil || *patched.AutoApprove {
		t.Errorf("patched = %+v, want autoApprove false passed through", patched)
	}
	if patched.Status != nil || patched.DependsOn != nil {
		t.Errorf("patched = %+v, want nothing else touched", patched)
	}
}

func TestCreateTicketMultipartTakesTheTicketBackWhenFilesFail(t *testing.T) {
	srv, b := newTicketsServer(t)
	b.tmu.Lock()
	b.failFiles = true
	b.tmu.Unlock()
	body, ct := multipartCreate(t, `{"title":"with files"}`, map[string]string{"note.txt": "hello"})
	res := postMultipart(t, srv, "/api/projects/PRJ-1/tickets", body, ct)
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("a failed file write = %d %s, want 500", res.StatusCode, readBody(t, res))
	}
	// The ticket is gone from the backend, so a dispatcher can never pick it up.
	for _, tk := range decode[[]Ticket](t, api(t, srv, http.MethodGet, "/api/projects/PRJ-1/tickets", "")) {
		if tk.ID == "TCK-9" {
			t.Error("the ticket stayed in the backend after its files failed")
		}
	}
	// When the take-back itself is refused - a dispatcher already started the
	// ticket - the answer says the ticket stayed rather than hiding it.
	b.tmu.Lock()
	b.failDelete = true
	b.tmu.Unlock()
	body, ct = multipartCreate(t, `{"title":"with files"}`, map[string]string{"note.txt": "hello"})
	res = postMultipart(t, srv, "/api/projects/PRJ-1/tickets", body, ct)
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("a failed take-back = %d %s, want 500", res.StatusCode, readBody(t, res))
	}
	if got := readBody(t, res); !strings.Contains(got, "stayed") {
		t.Errorf("a refused take-back = %q, want the answer to say the ticket stayed", got)
	}
}

func TestTicketJSONCarriesAttachmentMetadata(t *testing.T) {
	srv, b := newTicketsServer(t)
	b.tmu.Lock()
	b.tickets[0].Attachments = []TicketAttachment{{ID: "att-1", Name: "f.txt", Size: 4, MediaType: "text/plain"}}
	b.tmu.Unlock()
	got := decode[Ticket](t, api(t, srv, http.MethodGet, "/api/projects/PRJ-1/tickets/TCK-1", ""))
	if len(got.Attachments) != 1 || got.Attachments[0].ID != "att-1" || got.Attachments[0].MediaType != "text/plain" {
		t.Errorf("ticket attachments = %+v", got.Attachments)
	}
	// A ticket without files still answers with an array, never null.
	plain := decode[Ticket](t, api(t, srv, http.MethodGet, "/api/projects/PRJ-1/tickets/TCK-3", ""))
	if plain.Attachments == nil {
		t.Error("attachments = null, want []")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(readBody(t, api(t, srv, http.MethodGet, "/api/projects/PRJ-1/tickets/TCK-3", ""))), &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["attachments"]; !ok {
		t.Error("the ticket JSON has no attachments field")
	}
}
