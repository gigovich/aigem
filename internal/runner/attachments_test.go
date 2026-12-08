package runner

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachmentsKeepSameNamedFilesApart(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newTestTickets(t, dir)
	tk := mustCreate(t, ts, NewTicket{Title: "files", By: "you"})

	meta, err := ts.AddAttachment("PRJ-1", tk.ID, []NewAttachment{
		{Name: "report.txt", Data: []byte("first bytes")},
		{Name: "report.txt", Data: []byte("second bytes")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(meta) != 2 || meta[0].ID == meta[1].ID {
		t.Fatalf("metadata = %+v, want two distinct ids", meta)
	}
	if meta[0].Name != "report.txt" || meta[0].Size != int64(len("first bytes")) {
		t.Errorf("first metadata = %+v", meta[0])
	}
	first, err := ts.ReadAttachment("PRJ-1", tk.ID, meta[0].ID)
	if err != nil || !bytes.Equal(first, []byte("first bytes")) {
		t.Errorf("first read = %q, %v", first, err)
	}
	second, err := ts.ReadAttachment("PRJ-1", tk.ID, meta[1].ID)
	if err != nil || !bytes.Equal(second, []byte("second bytes")) {
		t.Errorf("second read = %q, %v", second, err)
	}
	// The bytes never live in tickets.json.
	raw, err := os.ReadFile(filepath.Join(dir, "projects", "PRJ-1", "tickets.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("first bytes")) || bytes.Contains(raw, []byte("second bytes")) {
		t.Error("tickets.json holds attachment bytes")
	}
}

func TestAttachmentsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newTestTickets(t, dir)
	tk := mustCreate(t, ts, NewTicket{Title: "files", By: "you"})
	meta, err := ts.AddAttachment("PRJ-1", tk.ID, []NewAttachment{
		{Name: "a.bin", Data: []byte{0, 1, 2, 3}},
	})
	if err != nil {
		t.Fatal(err)
	}

	again, _ := newTestTickets(t, dir)
	got, err := again.ReadAttachment("PRJ-1", tk.ID, meta[0].ID)
	if err != nil || !bytes.Equal(got, []byte{0, 1, 2, 3}) {
		t.Fatalf("after restart = %q, %v", got, err)
	}
	a, err := again.Attachment("PRJ-1", tk.ID, meta[0].ID)
	if err != nil || a.Name != "a.bin" || a.Size != 4 {
		t.Fatalf("metadata after restart = %+v, %v", a, err)
	}
}

func TestAttachmentsAreIsolatedPerProjectAndTicket(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newTestTickets(t, dir)
	one := mustCreate(t, ts, NewTicket{Title: "one", By: "you"})
	two := mustCreate(t, ts, NewTicket{Title: "two", By: "you"})
	meta, err := ts.AddAttachment("PRJ-1", one.ID, []NewAttachment{
		{Name: "secret.txt", Data: []byte("for one")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.ReadAttachment("PRJ-1", two.ID, meta[0].ID); !errors.Is(err, ErrNoAttachment) {
		t.Errorf("read on another ticket = %v, want ErrNoAttachment", err)
	}
	// A malformed project id never reaches the filesystem.
	if _, err := ts.ReadAttachment("PRJ-01", one.ID, meta[0].ID); !errors.Is(err, ErrNoProject) {
		t.Errorf("read on a malformed project = %v, want ErrNoProject", err)
	}
	if _, err := ts.ReadAttachment("PRJ-1", one.ID, "00000000000000000000000000000000"); !errors.Is(err, ErrNoAttachment) {
		t.Errorf("read of an unknown id = %v, want ErrNoAttachment", err)
	}
}

func TestARefusedCreateKeepsNoTicketAndNoFiles(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newTestTickets(t, dir)
	tk := mustCreate(t, ts, NewTicket{Title: "files", By: "you"})

	// A refused batch: the second file has no name, so nothing is stored at all.
	if _, err := ts.AddAttachment("PRJ-1", tk.ID, []NewAttachment{
		{Name: "good.txt", Data: []byte("kept?")},
		{Name: "  ", Data: []byte("refused")},
	}); err == nil {
		t.Fatal("a nameless file was accepted")
	}
	list, err := ts.List("PRJ-1")
	if err != nil || len(list) != 1 || len(list[0].Attachments) != 0 {
		t.Fatalf("after refusal = %+v, %v", list, err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "projects", "PRJ-1", "attachments"))
	if err == nil && len(entries) != 0 {
		t.Errorf("refused request left %v", entries)
	}

	// A ticket that does not exist: no bytes, no ticket.
	if _, err := ts.AddAttachment("PRJ-1", "TCK-99", []NewAttachment{
		{Name: "x.txt", Data: []byte("x")},
	}); !errors.Is(err, ErrNoTicket) {
		t.Errorf("create on a missing ticket = %v, want ErrNoTicket", err)
	}
}

func TestDeleteRemovesTheFilesWithTheTicket(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newTestTickets(t, dir)
	tk := mustCreate(t, ts, NewTicket{Title: "files", By: "you"})
	meta, err := ts.AddAttachment("PRJ-1", tk.ID, []NewAttachment{
		{Name: "gone.txt", Data: []byte("bye")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.Delete("PRJ-1", tk.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(attachmentPath(filepath.Join(dir, "projects", "PRJ-1"), meta[0].ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bytes survived the ticket: %v", err)
	}
	if _, err := ts.ReadAttachment("PRJ-1", tk.ID, meta[0].ID); !errors.Is(err, ErrNoTicket) {
		t.Errorf("read after delete = %v, want ErrNoTicket", err)
	}
}

func TestRemoveAttachmentDropsOnlyThatFile(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newTestTickets(t, dir)
	tk := mustCreate(t, ts, NewTicket{Title: "files", By: "you"})
	meta, err := ts.AddAttachment("PRJ-1", tk.ID, []NewAttachment{
		{Name: "keep.txt", Data: []byte("keep")},
		{Name: "drop.txt", Data: []byte("drop")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.RemoveAttachment("PRJ-1", tk.ID, meta[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(attachmentPath(filepath.Join(dir, "projects", "PRJ-1"), meta[1].ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bytes survived the removal: %v", err)
	}
	got, err := ts.ReadAttachment("PRJ-1", tk.ID, meta[0].ID)
	if err != nil || !bytes.Equal(got, []byte("keep")) {
		t.Errorf("the kept file = %q, %v", got, err)
	}
	if err := ts.RemoveAttachment("PRJ-1", tk.ID, meta[1].ID); !errors.Is(err, ErrNoAttachment) {
		t.Errorf("removing twice = %v, want ErrNoAttachment", err)
	}
}

func TestAnOldTicketsFileStillLoads(t *testing.T) {
	dir := t.TempDir()
	// A tickets.json from before attachments existed.
	old := `{"next":2,"tickets":[{"id":"TCK-1","repo":"","title":"old","body":"","status":"open","by":"you","created":"2026-01-01T00:00:00Z","updated":"2026-01-01T00:00:00Z"}]}`
	if err := os.MkdirAll(filepath.Join(dir, "projects", "PRJ-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "projects", "PRJ-1", "tickets.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	ts, _ := newTestTickets(t, dir)
	list, err := ts.List("PRJ-1")
	if err != nil || len(list) != 1 || list[0].Title != "old" {
		t.Fatalf("old file = %+v, %v", list, err)
	}
	// Calls without files keep working, and a new ticket can still take files.
	tk := mustCreate(t, ts, NewTicket{Title: "new", By: "you"})
	meta, err := ts.AddAttachment("PRJ-1", tk.ID, []NewAttachment{{Name: "n.txt", Data: []byte("n")}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ts.ReadAttachment("PRJ-1", tk.ID, meta[0].ID)
	if err != nil || !bytes.Equal(got, []byte("n")) {
		t.Fatalf("read = %q, %v", got, err)
	}
	// The rewritten file keeps the old ticket and the new metadata.
	var tab TicketTable
	raw, _ := os.ReadFile(filepath.Join(dir, "projects", "PRJ-1", "tickets.json"))
	if err := json.Unmarshal(raw, &tab); err != nil {
		t.Fatal(err)
	}
	if len(tab.Tickets) != 2 || tab.Tickets[0].Title != "old" || len(tab.Tickets[1].Attachments) != 1 {
		t.Fatalf("rewritten table = %+v", tab)
	}
	if !strings.Contains(string(raw), `"attachments"`) {
		t.Error("the rewritten file lost the attachments field")
	}
}

func TestAttachmentNamesAreNeverPaths(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newTestTickets(t, dir)
	tk := mustCreate(t, ts, NewTicket{Title: "files", By: "you"})
	meta, err := ts.AddAttachment("PRJ-1", tk.ID, []NewAttachment{
		{Name: "../../etc/passwd", Data: []byte("nope")},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The name is display only; the bytes sit under the opaque id.
	path := attachmentPath(filepath.Join(dir, "projects", "PRJ-1"), meta[0].ID)
	if _, err := os.Stat(path); err != nil {
		t.Errorf("stored file: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "projects", "PRJ-1", "attachments"))
	if len(entries) != 1 || entries[0].Name() != meta[0].ID {
		t.Errorf("attachment dir = %v, want only the opaque id", entries)
	}
	got, err := ts.ReadAttachment("PRJ-1", tk.ID, meta[0].ID)
	if err != nil || !bytes.Equal(got, []byte("nope")) {
		t.Fatalf("read = %q, %v", got, err)
	}
}

func TestAttachmentMIMEIsSniffedNotClaimed(t *testing.T) {
	dir := t.TempDir()
	ts, _ := newTestTickets(t, dir)
	tk := mustCreate(t, ts, NewTicket{Title: "files", By: "you"})
	meta, err := ts.AddAttachment("PRJ-1", tk.ID, []NewAttachment{
		{Name: "fake.png", Data: []byte("just text")},
		{Name: "real.png", Data: append([]byte("\x89PNG\r\n\x1a\n"), 0, 1, 2, 3)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(meta[0].MIME, "text/plain") {
		t.Errorf("fake.png sniffed as %q", meta[0].MIME)
	}
	if !strings.HasPrefix(meta[1].MIME, "image/png") {
		t.Errorf("real.png sniffed as %q", meta[1].MIME)
	}
}

func TestARunListsItsTicketsAndParentsFilesAndSeesTheirImages(t *testing.T) {
	ts, _ := newTestTickets(t, t.TempDir())
	tr := NewTicketRuns(TicketRunsConfig{Tickets: ts, Vision: func(ref string) bool { return ref == "mx/eyes" }})
	parent := mustCreate(t, ts, NewTicket{Title: "goal"})
	kid := mustCreate(t, ts, NewTicket{Title: "kid", Parent: parent.ID})
	png := func(n int) []byte { return append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, n)...) }
	add := func(id string, files ...NewAttachment) {
		if _, err := ts.AddAttachment("PRJ-1", id, files); err != nil {
			t.Fatal(err)
		}
	}
	add(kid.ID, NewAttachment{Name: "shot.png", Data: png(8)}, NewAttachment{Name: "notes.txt", Data: []byte("hi")},
		NewAttachment{Name: "huge.png", Data: png(maxRunImageBytes)})
	add(parent.ID, NewAttachment{Name: "a.png", Data: png(1)}, NewAttachment{Name: "b.png", Data: png(2)},
		NewAttachment{Name: "c.png", Data: png(3)}, NewAttachment{Name: "d.png", Data: png(4)})
	tk, err := ts.Get("PRJ-1", kid.ID)
	if err != nil {
		t.Fatal(err)
	}
	add(kid.ID, NewAttachment{Name: "gone\n- fake.png", Data: png(5)})
	gone, err := ts.Get("PRJ-1", kid.ID)
	if err != nil {
		t.Fatal(err)
	}
	lost := gone.Attachments[len(gone.Attachments)-1]
	if err := os.Remove(attachmentPath(ts.projectDir("PRJ-1"), lost.ID)); err != nil {
		t.Fatal(err)
	}
	tk.Attachments = append([]Attachment{lost}, tk.Attachments...)

	files, images := tr.attached("PRJ-1", tk.Ticket, "mx/eyes")
	if len(files) != 8 || len(images) != maxRunImages {
		t.Fatalf("files = %d, images = %d; want 8 files and %d images", len(files), len(images), maxRunImages)
	}
	if images[0].MediaType != "image/png" || images[0].Data != base64.StdEncoding.EncodeToString(png(8)) {
		t.Errorf("first image = %+v, want shot.png", images[0])
	}
	text := ticketText(tk.Ticket, files)
	for _, want := range []string{
		"- gone - fake.png (image/png, 13 bytes): not shown to you\n",
		"- shot.png (image/png, 16 bytes): shown to you as an image in this message\n",
		"- notes.txt (text/plain; charset=utf-8, 2 bytes): not shown to you\n",
		"- huge.png (image/png, 2097160 bytes): not shown to you\n",
		"- a.png (image/png, 9 bytes, from parent " + parent.ID + "): shown to you",
		"- d.png (image/png, 12 bytes, from parent " + parent.ID + "): not shown to you\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the ticket text lacks %q:\n%s", want, text)
		}
	}

	files, images = tr.attached("PRJ-1", tk.Ticket, "mx/blind")
	if len(files) != 8 || images != nil || strings.Contains(ticketText(tk.Ticket, files), "shown to you as") {
		t.Errorf("a model without vision got %d images or a shown file", len(images))
	}
	if !strings.Contains(ticketText(Ticket{ID: "TCK-9"}, nil), "TCK-9") ||
		strings.Contains(ticketText(Ticket{ID: "TCK-9"}, nil), "Attachments") {
		t.Error("a ticket without files has an attachments section")
	}
}
