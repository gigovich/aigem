package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// errNope is a failure the backend did not classify: the daemon's own fault,
// not the client's.
var errNope = errors.New("the model provider fell over")

// api performs an authenticated request, the way a signed-in page does.
func api(t *testing.T, srv *Server, method, path string, body string) *http.Response {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, srv.Base()+strings.TrimPrefix(path, "/"), rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+srv.Token())
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

func readBody(t *testing.T, res *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func decode[T any](t *testing.T, res *http.Response) T {
	t.Helper()
	var v T
	body := readBody(t, res)
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return v
}

// A collection is an array or it is nothing, and "nothing" costs every caller a
// null check the wire could have spared. A Go nil slice encodes as null, so
// this is one line away from being wrong at all times.
func TestAnEmptyRunListIsAnArrayAndNotNull(t *testing.T) {
	srv := newTestServer(t, Config{})
	res := api(t, srv, http.MethodGet, "/api/runs", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	if got := strings.TrimSpace(readBody(t, res)); got != "[]" {
		t.Errorf("body = %s, want []", got)
	}
}

func TestTheRunListIsServedOldestFirst(t *testing.T) {
	b := &fakeBackend{}
	srv := newTestServer(t, Config{Backend: b})
	for range 3 {
		if res := api(t, srv, http.MethodPost, "/api/runs", `{}`); res.StatusCode != http.StatusCreated {
			t.Fatalf("status = %d, want 201", res.StatusCode)
		}
	}
	runs := decode[[]Run](t, api(t, srv, http.MethodGet, "/api/runs", ""))
	var ids []string
	for _, r := range runs {
		ids = append(ids, r.ID)
	}
	if want := []string{"RUN-1", "RUN-2", "RUN-3"}; strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Errorf("ids = %v, want %v", ids, want)
	}
}

// Opening a run is a mutation, and the other tabs learn about it from the
// control stream rather than by polling. The revision has to move with it, or a
// page that is looking at the list has no way to know it is now stale.
func TestOpeningARunAnswersTheRecordAndPublishesIt(t *testing.T) {
	srv := newTestServer(t, Config{})
	c := dialControl(t, srv)
	hello := c.next()

	res := api(t, srv, http.MethodPost, "/api/runs", `{"title":"a first look"}`)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201", res.StatusCode)
	}
	run := decode[Run](t, res)
	if run.ID == "" || run.Title != "a first look" || !run.Live {
		t.Fatalf("run = %+v, want a live run carrying the title it was given", run)
	}

	f := c.next()
	if f.Type != "run.updated" {
		t.Fatalf("control message = %q, want run.updated", f.Type)
	}
	if f.Rev != hello.Rev+1 {
		t.Errorf("rev = %d, want %d", f.Rev, hello.Rev+1)
	}
	var got Run
	if err := json.Unmarshal(f.Data, &got); err != nil {
		t.Fatalf("decode %s: %v", f.Data, err)
	}
	if got.ID != run.ID {
		t.Errorf("published run = %q, want the one that was opened, %q", got.ID, run.ID)
	}
}

// A mode this phase does not serve is the client's mistake, and the reason for
// it is worth reading: the alternative is a button that does nothing.
func TestAModeThisPhaseDoesNotServeIsRefusedWithItsReason(t *testing.T) {
	srv := newTestServer(t, Config{})
	res := api(t, srv, http.MethodPost, "/api/runs", `{"mode":"autonomous"}`)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", res.StatusCode)
	}
	if body := readBody(t, res); !strings.Contains(body, "autonomous") {
		t.Errorf("body = %q, want the mode that was refused", body)
	}
}

// Everything the backend cannot classify is the daemon's own fault, and the
// detail stays in the log: an error assembled inside the agent is not a
// sentence anyone at a browser can act on, and it is where a path or a
// provider's message would otherwise leak into a page.
func TestAFailureTheBackendDidNotClassifyIsAnsweredWithoutItsDetail(t *testing.T) {
	b := &fakeBackend{openErr: errNope}
	srv := newTestServer(t, Config{Backend: b})
	res := api(t, srv, http.MethodPost, "/api/runs", `{}`)
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", res.StatusCode)
	}
	if body := readBody(t, res); strings.Contains(body, errNope.Error()) {
		t.Errorf("body = %q, it repeats the internal error", body)
	}
}

func TestAnUnknownRunIs404OnEveryRouteThatNamesOne(t *testing.T) {
	srv := newTestServer(t, Config{})
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/runs/RUN-9"},
		{http.MethodDelete, "/api/runs/RUN-9"},
		{http.MethodPost, "/api/runs/RUN-9/pause"},
		{http.MethodPost, "/api/runs/RUN-9/resume"},
		{http.MethodGet, "/api/runs/RUN-9/events"},
		{http.MethodGet, "/api/runs/RUN-9/artifacts"},
	} {
		res := api(t, srv, tc.method, tc.path, "")
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", tc.method, tc.path, res.StatusCode)
		}
	}
}

// The delete a stale tab must not get through: a run that is still live is
// refused with a conflict, and nothing about it is touched - it stays in the
// list, still live, with its conversation.
func TestDeletingALiveRunIsAConflictAndLeavesItAlone(t *testing.T) {
	srv := newTestServer(t, Config{})
	opened := decode[Run](t, api(t, srv, http.MethodPost, "/api/runs", `{}`))

	res := api(t, srv, http.MethodDelete, "/api/runs/"+opened.ID, "")
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want 409", res.StatusCode)
	}
	if body := readBody(t, res); !strings.Contains(body, "live") {
		t.Errorf("body = %q, want the reason the run is live", body)
	}
	got := decode[Run](t, api(t, srv, http.MethodGet, "/api/runs/"+opened.ID, ""))
	if !got.Live || got.Status != "open" {
		t.Errorf("run after the refused delete = %+v, want the live run untouched", got)
	}
	if runs := decode[[]Run](t, api(t, srv, http.MethodGet, "/api/runs", "")); len(runs) != 1 {
		t.Errorf("the list holds %d runs after a refused delete, want 1", len(runs))
	}
}

// Deleting takes a settled run out of the list. The other tabs learn of it from
// the run.updated the registry publishes, so the router publishes nothing
// itself.
func TestDeletingASettledRunIs204AndDropsItFromTheList(t *testing.T) {
	srv := newTestServer(t, Config{})
	c := dialControl(t, srv)
	hello := c.next()
	opened := decode[Run](t, api(t, srv, http.MethodPost, "/api/runs", `{}`))
	_ = c.next() // run.updated for the open
	if res := api(t, srv, http.MethodPost, "/api/runs/"+opened.ID+"/stop", ""); res.StatusCode != http.StatusNoContent {
		t.Fatalf("stop = %d, want 204", res.StatusCode)
	}
	_ = c.next() // run.updated for the stop

	res := api(t, srv, http.MethodDelete, "/api/runs/"+opened.ID, "")
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", res.StatusCode)
	}
	if f := c.next(); f.Type != "run.updated" || f.Rev != hello.Rev+3 {
		t.Errorf("control message = %q at rev %d, want run.updated at %d",
			f.Type, f.Rev, hello.Rev+3)
	}
	if runs := decode[[]Run](t, api(t, srv, http.MethodGet, "/api/runs", "")); len(runs) != 0 {
		t.Errorf("the list holds %d runs after a delete, want 0", len(runs))
	}
}

func TestDeletingAClosedRunIs204(t *testing.T) {
	b := &fakeBackend{}
	srv := newTestServer(t, Config{Backend: b})
	b.seed(Run{ID: "RUN-1", Status: "closed"})
	if res := api(t, srv, http.MethodDelete, "/api/runs/RUN-1", ""); res.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", res.StatusCode)
	}
	if res := api(t, srv, http.MethodGet, "/api/runs/RUN-1", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("reading a deleted run = %d, want 404", res.StatusCode)
	}
}

// The second of two tabs pressing Delete finds nothing left to delete.
func TestDeletingARunTwiceIs404TheSecondTime(t *testing.T) {
	srv := newTestServer(t, Config{})
	opened := decode[Run](t, api(t, srv, http.MethodPost, "/api/runs", `{}`))
	if res := api(t, srv, http.MethodPost, "/api/runs/"+opened.ID+"/stop", ""); res.StatusCode != http.StatusNoContent {
		t.Fatalf("stop = %d, want 204", res.StatusCode)
	}
	for i, want := range []int{http.StatusNoContent, http.StatusNotFound} {
		if res := api(t, srv, http.MethodDelete, "/api/runs/"+opened.ID, ""); res.StatusCode != want {
			t.Fatalf("delete %d = %d, want %d", i+1, res.StatusCode, want)
		}
	}
}

// The timeline is read in pages, and the page is what the client asked for
// after the cursor it gave. The events go out as the session encoded them.
func TestTheTimelineIsPagedFromACursor(t *testing.T) {
	b := &fakeBackend{}
	srv := newTestServer(t, Config{Backend: b})
	run := decode[Run](t, api(t, srv, http.MethodPost, "/api/runs", `{}`))
	for _, k := range []string{"user_message", "turn_start", "content", "turn_end"} {
		b.emit(run.ID, `"kind":"`+k+`"`)
	}

	all := decode[[]json.RawMessage](t, api(t, srv, http.MethodGet,
		"/api/runs/"+run.ID+"/events", ""))
	if len(all) != 4 {
		t.Fatalf("got %d events, want 4", len(all))
	}
	if !bytes.Contains(all[0], []byte(`"kind":"user_message"`)) {
		t.Errorf("first event = %s, want the session's own bytes", all[0])
	}

	rest := decode[[]json.RawMessage](t, api(t, srv, http.MethodGet,
		"/api/runs/"+run.ID+"/events?since=2&limit=1", ""))
	if len(rest) != 1 || !bytes.Contains(rest[0], []byte(`"seq":3`)) {
		t.Fatalf("page after seq 2 = %s, want one event at seq 3", rest)
	}
}

func TestAnEmptyTimelineIsAnArrayAndNotNull(t *testing.T) {
	srv := newTestServer(t, Config{})
	run := decode[Run](t, api(t, srv, http.MethodPost, "/api/runs", `{}`))
	res := api(t, srv, http.MethodGet, "/api/runs/"+run.ID+"/events", "")
	if got := strings.TrimSpace(readBody(t, res)); got != "[]" {
		t.Errorf("body = %s, want []", got)
	}
}

// Every cursor on this API is a non-negative whole number. One parser is one
// rule, and a client that sends anything else finds out at the request rather
// than by getting a page it did not ask for.
func TestACursorThatIsNotANonNegativeNumberIsRefused(t *testing.T) {
	srv := newTestServer(t, Config{})
	run := decode[Run](t, api(t, srv, http.MethodPost, "/api/runs", `{}`))
	for _, q := range []string{
		"?since=-1", "?since=later", "?since=1.5", "?limit=-1", "?limit=all",
		"?limit=-99999999999999999999",
	} {
		res := api(t, srv, http.MethodGet, "/api/runs/"+run.ID+"/events"+q, "")
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", q, res.StatusCode)
		}
	}
}

// A gap the journal can no longer fill is not something a client retries: it
// reloads, and 410 is how it is told to.
func TestAHistoryThatNoLongerReachesThePointIsGone(t *testing.T) {
	b := &fakeBackend{eventsErr: ErrHistoryGone}
	srv := newTestServer(t, Config{Backend: b})
	b.seed(Run{ID: "RUN-1", Status: "open", Live: true})
	res := api(t, srv, http.MethodGet, "/api/runs/RUN-1/events?since=90", "")
	if res.StatusCode != http.StatusGone {
		t.Fatalf("status = %d, want 410", res.StatusCode)
	}
}

func TestArtifactsAreServedForARunAndAreAnArrayWhenThereAreNone(t *testing.T) {
	b := &fakeBackend{}
	srv := newTestServer(t, Config{Backend: b})
	b.seed(Run{ID: "RUN-1", Status: "open", Live: true})
	res := api(t, srv, http.MethodGet, "/api/runs/RUN-1/artifacts", "")
	if got := strings.TrimSpace(readBody(t, res)); got != "[]" {
		t.Errorf("body = %s, want []", got)
	}

	b.mu.Lock()
	b.runs["RUN-1"].arts = []Artifact{{Path: "/w/main.go", Old: "a", New: "b"}}
	b.mu.Unlock()
	arts := decode[[]Artifact](t, api(t, srv, http.MethodGet, "/api/runs/RUN-1/artifacts", ""))
	if len(arts) != 1 || arts[0].Path != "/w/main.go" || arts[0].New != "b" {
		t.Errorf("artifacts = %+v, want the one change with both sides", arts)
	}
}

// The timeline shows an oversized tool result as its head; the whole of it is
// what this route serves, as the text it is rather than as a JSON string with
// every newline escaped.
func TestABlobIsServedAsTheTextItIs(t *testing.T) {
	b := &fakeBackend{}
	srv := newTestServer(t, Config{Backend: b})
	body := "line one\nline two\n"
	b.seed(Run{ID: "RUN-1", Status: "open", Live: true})
	b.mu.Lock()
	b.runs["RUN-1"].blobs = map[uint64]string{7: body}
	b.mu.Unlock()

	res := api(t, srv, http.MethodGet, "/api/runs/RUN-1/blobs/7", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	if got := res.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/plain; charset=utf-8", got)
	}
	// The one route that hands a browser a tool's own output has to keep the
	// headers that stop it being sniffed into something executable.
	if got := res.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if res.Header.Get("Content-Security-Policy") == "" {
		t.Error("a served blob carries no content policy")
	}
	if got := readBody(t, res); got != body {
		t.Errorf("body = %q, want %q", got, body)
	}
}

// An event that was never trimmed has no stored body, and a run that does not
// exist has no events at all. Both are a document that is not there, so both
// are a 404 - but they are different sentences, because they are what tells a
// client to reload the run from one that says to go on rendering the head.
func TestABlobThatWasNeverStoredIs404(t *testing.T) {
	b := &fakeBackend{}
	srv := newTestServer(t, Config{Backend: b})
	b.seed(Run{ID: "RUN-1", Status: "open", Live: true})
	for _, tc := range []struct{ path, says string }{
		{"/api/runs/RUN-1/blobs/7", "that event has no stored body"},
		{"/api/runs/RUN-nope/blobs/7", "no such run"},
	} {
		res := api(t, srv, http.MethodGet, tc.path, "")
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", tc.path, res.StatusCode)
		}
		if got := strings.TrimSpace(readBody(t, res)); got != tc.says {
			t.Errorf("GET %s said %q, want %q", tc.path, got, tc.says)
		}
	}
}

// A seq is the same non-negative whole number every other cursor on this API
// is, and one that is not is the client's mistake rather than a lookup for a
// path element that could be anything.
func TestABlobSeqThatIsNotANumberIsRefused(t *testing.T) {
	b := &fakeBackend{}
	srv := newTestServer(t, Config{Backend: b})
	b.seed(Run{ID: "RUN-1", Status: "open", Live: true})
	// ".." is deliberately absent: a client normalises it out of the path before
	// the request leaves, so it is not a shape this handler can be reached with.
	for _, seq := range []string{"-1", "seven", "1e3", "0x7", "18446744073709551616"} {
		res := api(t, srv, http.MethodGet, "/api/runs/RUN-1/blobs/"+seq, "")
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("GET .../blobs/%s = %d, want 400", seq, res.StatusCode)
		}
	}
}

// A failure the backend did not classify is the daemon's own, and it must not
// arrive as a 404 that tells the page the body was never kept.
//
// This pins the router alone. What the shipped adapter does with an error it
// has not classified is answer a *Refusal - a 400 whose text is meant to be
// read - and that is webRunError's deliberate choice, argued where it is made.
// Both are answers the router has to have; only the second is what a running
// daemon produces.
func TestABlobTheDaemonCouldNotReadIs500(t *testing.T) {
	b := &fakeBackend{blobErr: errNope}
	srv := newTestServer(t, Config{Backend: b})
	b.seed(Run{ID: "RUN-1", Status: "open", Live: true})
	res := api(t, srv, http.MethodGet, "/api/runs/RUN-1/blobs/7", "")
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", res.StatusCode)
	}
	if strings.Contains(readBody(t, res), errNope.Error()) {
		t.Error("the daemon's own failure was quoted to the browser")
	}
}

// A run whose session is gone still answers reads. It is the difference between
// a closed conversation a person can look back at and one that has
// disappeared. What it refuses is the socket, which runsocket_test.go pins.
func TestAClosedRunStillServesItsTimeline(t *testing.T) {
	b := &fakeBackend{}
	srv := newTestServer(t, Config{Backend: b})
	b.seed(Run{ID: "RUN-1", Status: "closed"}, RunEvent(`{"seq":1,"kind":"turn_end"}`))

	events := decode[[]json.RawMessage](t, api(t, srv, http.MethodGet,
		"/api/runs/RUN-1/events", ""))
	if len(events) != 1 {
		t.Fatalf("got %d events from a closed run, want 1", len(events))
	}
}

func TestTheRunRoutesRefuseOtherMethods(t *testing.T) {
	srv := newTestServer(t, Config{})
	for _, tc := range []struct{ method, path, allow string }{
		{http.MethodPut, "/api/runs", "GET, HEAD, POST"},
		{http.MethodPost, "/api/runs/RUN-1", "GET, HEAD, DELETE"},
		{http.MethodGet, "/api/runs/RUN-1/pause", "POST"},
		{http.MethodGet, "/api/runs/RUN-1/resume", "POST"},
		{http.MethodPost, "/api/runs/RUN-1/events", "GET, HEAD"},
		{http.MethodPost, "/api/runs/RUN-1/artifacts", "GET, HEAD"},
		{http.MethodPost, "/api/runs/RUN-1/blobs/7", "GET, HEAD"},
		{http.MethodPost, "/api/runs/RUN-1/socket", "GET, HEAD"},
	} {
		res := api(t, srv, tc.method, tc.path, "")
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", tc.method, tc.path, res.StatusCode)
		}
		if got := res.Header.Get("Allow"); got != tc.allow {
			t.Errorf("%s Allow = %q, want %q", tc.path, got, tc.allow)
		}
	}
}

// A body with no bound is a signed-in page's mistake turned into the daemon's
// memory.
func TestACreateBodyPastTheBoundIsRefused(t *testing.T) {
	srv := newTestServer(t, Config{})
	body := `{"title":"` + strings.Repeat("x", maxRunBody) + `"}`
	res := api(t, srv, http.MethodPost, "/api/runs", body)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", res.StatusCode)
	}
}

// A second document in the same body is a field the server would otherwise
// ignore in silence.
func TestACreateBodyWithMoreThanOneDocumentIsRefused(t *testing.T) {
	srv := newTestServer(t, Config{})
	res := api(t, srv, http.MethodPost, "/api/runs", `{} {"title":"and another"}`)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", res.StatusCode)
	}
}

// The whole API is closed by default. This is the run half of that promise.
//
// Every method as well as every path: the mux matches method-qualified
// patterns, so a route registered on the server's bare mux rather than through
// s.api is only reachable - and only detectable - by the method it was
// registered under. Probing GET alone would have left "open a run" and "delete a
// run" answerable by anyone who could reach the port.
func TestTheRunRoutesNeedACredential(t *testing.T) {
	b := &fakeBackend{}
	srv := newTestServer(t, Config{Backend: b})
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/runs"},
		{http.MethodPost, "/api/runs"},
		{http.MethodGet, "/api/runs/RUN-1"},
		{http.MethodDelete, "/api/runs/RUN-1"},
		{http.MethodPost, "/api/runs/RUN-1/pause"},
		{http.MethodPost, "/api/runs/RUN-1/resume"},
		{http.MethodGet, "/api/runs/RUN-1/events"},
		{http.MethodGet, "/api/runs/RUN-1/artifacts"},
		{http.MethodGet, "/api/runs/RUN-1/blobs/7"},
		{http.MethodGet, "/api/runs/RUN-1/socket"},
	} {
		req, err := http.NewRequest(tc.method, srv.Base()+strings.TrimPrefix(tc.path, "/"),
			strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s = %d with no credential, want 401",
				tc.method, tc.path, res.StatusCode)
		}
	}
	// And nothing happened: a mutation that answered 401 after doing the work
	// would pass every status assertion above.
	if runs, _ := b.Runs(context.Background()); len(runs) != 0 {
		t.Errorf("an unauthenticated request opened %d runs", len(runs))
	}
}

// The 201 is the one answer on this API written with an explicit status, which
// is the one place a Content-Type can be set after net/http has already
// snapshotted the header block and be silently dropped.
func TestOpeningARunAnswersJSON(t *testing.T) {
	srv := newTestServer(t, Config{})
	res := api(t, srv, http.MethodPost, "/api/runs", `{}`)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201", res.StatusCode)
	}
	if got := res.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
}

// The page cap is what stops one request from serialising an entire journal.
// Absent, zero and past it all mean the same thing: as much as the daemon will
// give, which is one page.
func TestAPageIsCappedWhateverTheClientAsksFor(t *testing.T) {
	b := &fakeBackend{}
	srv := newTestServer(t, Config{Backend: b})
	run := decode[Run](t, api(t, srv, http.MethodPost, "/api/runs", `{}`))
	for range maxEventPage + 5 {
		b.emit(run.ID, `"kind":"content"`)
	}
	// The last is past the range of an int, which is still a number and still
	// means "as much as you will give me".
	for _, q := range []string{"", "?limit=0", "?limit=999999", "?limit=99999999999999999999"} {
		page := decode[[]json.RawMessage](t, api(t, srv, http.MethodGet,
			"/api/runs/"+run.ID+"/events"+q, ""))
		if len(page) != maxEventPage {
			t.Errorf("limit %q gave %d events, want the cap of %d", q, len(page), maxEventPage)
		}
	}
	// And a smaller one is honoured, so the cap is a ceiling and not the answer.
	if page := decode[[]json.RawMessage](t, api(t, srv, http.MethodGet,
		"/api/runs/"+run.ID+"/events?limit=3", "")); len(page) != 3 {
		t.Errorf("limit=3 gave %d events, want 3", len(page))
	}
}

// A page reads the feature map rather than the version string, so a route that
// exists and is not named there is a screen the UI hides for no reason.
func TestTheFeatureMapNamesTheRunsApi(t *testing.T) {
	srv := newTestServer(t, Config{})
	meta := decode[metaResponse](t, api(t, srv, http.MethodGet, "/api/meta", ""))
	if !meta.Features["runs"] {
		t.Errorf("features = %v, want runs among them", meta.Features)
	}
}

// A capacity ceiling is the one refusal on this API a client should retry
// rather than correct: nothing about the request is wrong, and closing a run
// makes room. It is answered the way the socket cap already answers, so a page
// has one shape for "not now" rather than two.
func TestARunTheDaemonHasNoRoomForIsARetry(t *testing.T) {
	b := &fakeBackend{openErr: Refuse(errors.New("32 are open, and 32 is the limit"))}
	srv := newTestServer(t, Config{Backend: b})
	// A plain refusal is the client's mistake: 400, no Retry-After.
	res := api(t, srv, http.MethodPost, "/api/runs", `{}`)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("a refusal = %d, want 400", res.StatusCode)
	}

	b.mu.Lock()
	b.openErr = fmt.Errorf("%w: 32 are open, and 32 is the limit", ErrBusy)
	b.mu.Unlock()
	res = api(t, srv, http.MethodPost, "/api/runs", `{}`)
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("at capacity = %d, want 503", res.StatusCode)
	}
	if res.Header.Get("Retry-After") == "" {
		t.Error("the refusal does not say to retry")
	}
	if body := readBody(t, res); !strings.Contains(body, "32 is the limit") {
		t.Errorf("body = %q, want what it said about the limit", body)
	}
}

func TestStoppingARunEndsItsSessionAndKeepsTheRecord(t *testing.T) {
	srv := newTestServer(t, Config{Backend: &fakeBackend{}})
	run := decode[Run](t, api(t, srv, http.MethodPost, "/api/runs", `{}`))
	if res := api(t, srv, http.MethodPost, "/api/runs/"+run.ID+"/stop", ""); res.StatusCode != http.StatusNoContent {
		t.Fatalf("stop = %d, want 204", res.StatusCode)
	}
	if got := decode[Run](t, api(t, srv, http.MethodGet, "/api/runs/"+run.ID, "")); got.Live || got.Status != "closed" {
		t.Errorf("after stop = %+v", got)
	}
	if res := api(t, srv, http.MethodPost, "/api/runs/"+run.ID+"/stop", ""); res.StatusCode != http.StatusConflict {
		t.Errorf("second stop = %d, want 409", res.StatusCode)
	}
	if res := api(t, srv, http.MethodPost, "/api/runs/RUN-99/stop", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("unknown run = %d, want 404", res.StatusCode)
	}
	res := api(t, srv, http.MethodGet, "/api/runs/"+run.ID+"/stop", "")
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET stop = %d, want 405", res.StatusCode)
	}
}

// Pausing is the pause button: the run keeps its id and its history, turns
// paused and not live, and the same call brings it back under its own id. The
// other tabs learn of both from the run.updated the registry publishes.
func TestPausingAndResumingARunKeepsItUnderItsOwnID(t *testing.T) {
	srv := newTestServer(t, Config{})
	c := dialControl(t, srv)
	hello := c.next()
	run := decode[Run](t, api(t, srv, http.MethodPost, "/api/runs", `{}`))
	_ = c.next() // run.updated for the open

	if res := api(t, srv, http.MethodPost, "/api/runs/"+run.ID+"/pause", ""); res.StatusCode != http.StatusNoContent {
		t.Fatalf("pause = %d, want 204", res.StatusCode)
	}
	paused := decode[Run](t, api(t, srv, http.MethodGet, "/api/runs/"+run.ID, ""))
	if paused.ID != run.ID || paused.Live || paused.Status != "paused" {
		t.Errorf("after pause = %+v, want the same run paused and not live", paused)
	}
	if f := c.next(); f.Type != "run.updated" || f.Rev != hello.Rev+2 {
		t.Errorf("control message = %q at rev %d, want run.updated at %d",
			f.Type, f.Rev, hello.Rev+2)
	}

	if res := api(t, srv, http.MethodPost, "/api/runs/"+run.ID+"/resume", ""); res.StatusCode != http.StatusNoContent {
		t.Fatalf("resume = %d, want 204", res.StatusCode)
	}
	back := decode[Run](t, api(t, srv, http.MethodGet, "/api/runs/"+run.ID, ""))
	if back.ID != run.ID || !back.Live || back.Status != "open" {
		t.Errorf("after resume = %+v, want the same run live again", back)
	}
	if f := c.next(); f.Type != "run.updated" || f.Rev != hello.Rev+3 {
		t.Errorf("control message = %q at rev %d, want run.updated at %d",
			f.Type, f.Rev, hello.Rev+3)
	}
}

// Pausing something that is not live, and resuming something that is not
// paused, are the state conflicts a stale tab meets. A closed run is final:
// neither of the two applies to it, and the run is left exactly as it was.
func TestPausingAndResumingTheWrongStateIsAConflict(t *testing.T) {
	srv := newTestServer(t, Config{})
	closed := decode[Run](t, api(t, srv, http.MethodPost, "/api/runs", `{}`))
	if res := api(t, srv, http.MethodPost, "/api/runs/"+closed.ID+"/stop", ""); res.StatusCode != http.StatusNoContent {
		t.Fatalf("stop = %d, want 204", res.StatusCode)
	}
	for _, op := range []string{"pause", "resume"} {
		res := api(t, srv, http.MethodPost, "/api/runs/"+closed.ID+"/"+op, "")
		if res.StatusCode != http.StatusConflict {
			t.Errorf("%s a closed run = %d, want 409", op, res.StatusCode)
		}
	}
	if got := decode[Run](t, api(t, srv, http.MethodGet, "/api/runs/"+closed.ID, "")); got.Live || got.Status != "closed" {
		t.Errorf("run after the refused pause and resume = %+v, want still closed", got)
	}

	// A second pause lands on a paused run, which is already paused.
	live := decode[Run](t, api(t, srv, http.MethodPost, "/api/runs", `{}`))
	if res := api(t, srv, http.MethodPost, "/api/runs/"+live.ID+"/pause", ""); res.StatusCode != http.StatusNoContent {
		t.Fatalf("pause = %d, want 204", res.StatusCode)
	}
	if res := api(t, srv, http.MethodPost, "/api/runs/"+live.ID+"/pause", ""); res.StatusCode != http.StatusConflict {
		t.Errorf("second pause = %d, want 409", res.StatusCode)
	}
	if got := decode[Run](t, api(t, srv, http.MethodGet, "/api/runs/"+live.ID, "")); got.Live || got.Status != "paused" {
		t.Errorf("run = %+v, want still paused", got)
	}
}

// A paused run is the one the delete button appears for: once the run has
// settled, deleting it succeeds like deleting any other closed one.
func TestDeletingAPausedRunIs204(t *testing.T) {
	b := &fakeBackend{}
	srv := newTestServer(t, Config{Backend: b})
	b.seed(Run{ID: "RUN-1", Status: "paused"})
	if res := api(t, srv, http.MethodDelete, "/api/runs/RUN-1", ""); res.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", res.StatusCode)
	}
	if res := api(t, srv, http.MethodGet, "/api/runs/RUN-1", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("reading a deleted run = %d, want 404", res.StatusCode)
	}
}
