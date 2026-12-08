package runner

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Attachments live beside the ticket's metadata, never inside it. tickets.json holds only
// what a listing needs - an opaque id, the display name, the size and the sniffed MIME -
// while the bytes sit in the project's state directory under a name only this package
// derives. A user's name is never a path: it is stored for display and nothing else.

// maxAttachmentBytes caps one attachment.
const maxAttachmentBytes = 32 << 20

// ErrNoAttachment is returned for an attachment id the ticket does not hold.
var ErrNoAttachment = errors.New("runner: no such attachment")

// Attachment is the metadata tickets.json keeps for one file.
type Attachment struct {
	ID   string    `json:"id"`
	Name string    `json:"name"`
	Size int64     `json:"size"`
	MIME string    `json:"mime"`
	At   time.Time `json:"at"`
}

// NewAttachment is one file a caller hands to a ticket. Name is for display only.
type NewAttachment struct {
	Name string
	Data []byte
}

// attachmentPath is where one attachment's bytes live. The id is opaque and hex, so the
// path is built from state this package controls alone.
func attachmentPath(projectDir, id string) string {
	return filepath.Join(projectDir, "attachments", id)
}

// attachmentID returns a fresh opaque id, or an error when the machine has no randomness.
func attachmentID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("runner: could not mint an attachment id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// sniffMIME reports the content type the bytes look like, never what a name claims.
func sniffMIME(name string, data []byte) string {
	if t := http.DetectContentType(data); t != "text/plain; charset=utf-8" {
		return t
	}
	// The bytes are text; the name may still say what kind (a .md or .json file),
	// but only when the bytes really are text - a claimed image type never wins.
	if t := mime.TypeByExtension(strings.ToLower(filepath.Ext(name))); t != "" && strings.HasPrefix(t, "text/") {
		return t
	}
	return "text/plain; charset=utf-8"
}

// AddAttachment stores files on a ticket and returns their metadata. The bytes land first
// and the metadata second, so a failed write leaves no ticket pointing at a file that is
// not there, and any bytes already written are removed - a refused request never keeps its
// files.
func (t *Tickets) AddAttachment(project, id string, files []NewAttachment) ([]Attachment, error) {
	if len(files) == 0 {
		return nil, refuse("a ticket needs at least one file")
	}
	t.mu.Lock()
	b, err := t.bookLocked(project)
	if err != nil {
		t.mu.Unlock()
		return nil, err
	}
	i := findTicket(b.table.Tickets, id)
	if i < 0 {
		t.mu.Unlock()
		return nil, ErrNoTicket
	}
	dir := t.projectDir(project)
	var written []string
	meta := make([]Attachment, 0, len(files))
	for _, f := range files {
		name := strings.TrimSpace(f.Name)
		if name == "" {
			t.removeFiles(dir, written)
			t.mu.Unlock()
			return nil, refuse("an attachment needs a name")
		}
		if len(f.Data) > maxAttachmentBytes {
			t.removeFiles(dir, written)
			t.mu.Unlock()
			return nil, refuse("%s is over the %d MiB limit", name, maxAttachmentBytes>>20)
		}
		newID, err := attachmentID()
		if err != nil {
			t.removeFiles(dir, written)
			t.mu.Unlock()
			return nil, err
		}
		if err := writeAttachment(dir, newID, f.Data); err != nil {
			t.removeFiles(dir, written)
			t.mu.Unlock()
			return nil, fmt.Errorf("runner: could not store the attachment of %s: %w", id, err)
		}
		written = append(written, newID)
		meta = append(meta, Attachment{
			ID: newID, Name: name, Size: int64(len(f.Data)),
			MIME: sniffMIME(name, f.Data), At: t.now(),
		})
	}
	next := cloneTable(b.table)
	next.Tickets[i].Attachments = append(next.Tickets[i].Attachments, meta...)
	next.Tickets[i].Updated = t.now()
	if b.file != nil {
		if err := b.file.Save(next); err != nil {
			t.removeFiles(dir, written)
			t.mu.Unlock()
			return nil, fmt.Errorf("runner: could not write the tickets of %s: %w", project, err)
		}
	}
	b.table = next
	t.mu.Unlock()
	t.notify(project, ticketView(next.Tickets, next.Tickets[i]))
	return meta, nil
}

// Attachment returns the metadata of one of a ticket's files.
func (t *Tickets) Attachment(project, id, aid string) (Attachment, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.attachmentLocked(project, id, aid)
}

// attachmentLocked is Attachment's body for callers already holding the lock.
func (t *Tickets) attachmentLocked(project, id, aid string) (Attachment, error) {
	b, err := t.bookLocked(project)
	if err != nil {
		return Attachment{}, err
	}
	i := findTicket(b.table.Tickets, id)
	if i < 0 {
		return Attachment{}, ErrNoTicket
	}
	for _, a := range b.table.Tickets[i].Attachments {
		if a.ID == aid {
			return a, nil
		}
	}
	return Attachment{}, ErrNoAttachment
}

// ReadAttachment streams one of a ticket's file's bytes, found by project, ticket and the
// attachment's opaque id. This is the read the adapter offers.
func (t *Tickets) ReadAttachment(project, id, aid string) ([]byte, error) {
	t.mu.Lock()
	a, err := t.attachmentLocked(project, id, aid)
	t.mu.Unlock()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(attachmentPath(t.projectDir(project), a.ID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoAttachment
		}
		return nil, fmt.Errorf("runner: could not read the attachment of %s: %w", id, err)
	}
	return data, nil
}

// RemoveAttachment deletes one of a ticket's files: the metadata first, then the bytes, so
// a failed write never leaves a ticket pointing at a file that is gone.
func (t *Tickets) RemoveAttachment(project, id, aid string) error {
	t.mu.Lock()
	b, err := t.bookLocked(project)
	if err != nil {
		t.mu.Unlock()
		return err
	}
	i := findTicket(b.table.Tickets, id)
	if i < 0 {
		t.mu.Unlock()
		return ErrNoTicket
	}
	found := -1
	for k, a := range b.table.Tickets[i].Attachments {
		if a.ID == aid {
			found = k
			break
		}
	}
	if found < 0 {
		t.mu.Unlock()
		return ErrNoAttachment
	}
	next := cloneTable(b.table)
	next.Tickets[i].Attachments = slicesDeleteAt(next.Tickets[i].Attachments, found)
	next.Tickets[i].Updated = t.now()
	if b.file != nil {
		if err := b.file.Save(next); err != nil {
			t.mu.Unlock()
			return fmt.Errorf("runner: could not write the tickets of %s: %w", project, err)
		}
	}
	b.table = next
	t.mu.Unlock()
	if err := os.Remove(attachmentPath(t.projectDir(project), aid)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("runner: could not remove the attachment of %s: %w", id, err)
	}
	t.notify(project, ticketView(next.Tickets, next.Tickets[i]))
	return nil
}

// dropAttachments returns the ids of every file a ticket holds, for the delete path that
// takes the ticket away; the bytes are removed once the table without it is on disk.
func dropAttachments(tk Ticket) []string {
	ids := make([]string, 0, len(tk.Attachments))
	for _, a := range tk.Attachments {
		ids = append(ids, a.ID)
	}
	return ids
}

// projectDir is the project's state directory, where attachments live.
func (t *Tickets) projectDir(project string) string {
	return filepath.Join(t.dir, "projects", project)
}

// writeAttachment puts the bytes at their opaque path.
func writeAttachment(dir, id string, data []byte) error {
	path := attachmentPath(dir, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// removeFiles deletes stored bytes, ignoring files that are already gone.
func (t *Tickets) removeFiles(dir string, ids []string) {
	for _, id := range ids {
		os.Remove(attachmentPath(dir, id))
	}
}

func slicesDeleteAt(s []Attachment, i int) []Attachment {
	return append(s[:i:i], s[i+1:]...)
}
