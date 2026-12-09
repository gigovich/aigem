package uisession

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func kindsOf(evs []Event) []Kind {
	out := make([]Kind, len(evs))
	for i, ev := range evs {
		out[i] = ev.Kind
	}
	return out
}

// Stream deltas reach a live client, but what is kept is one thought per block
// of reasoning, so a long run reads back in a handful of events.
func TestDeltasAreLiveOnlyAndThinkingIsStoredWhole(t *testing.T) {
	l := journalSession(t, 64)
	ch, stop, err := l.Subscribe(Client{ID: "c"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := l.Submit("hello", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, KindTurnEnd)
	id := l.Meta().ID

	l.emit(Event{Kind: KindReasoning, Text: "Let"})
	delta := l.Seq()
	l.emit(Event{Kind: KindPresence})
	l.emit(Event{Kind: KindContent, Text: "hi"})
	l.emit(Event{Kind: KindReasoning, Text: "'s go"})
	l.emit(Event{Kind: KindNotice, Text: "done"})

	var live []Kind
	for ev := waitFor(t, ch, KindReasoning); ev.Kind != KindNotice; ev = <-ch {
		live = append(live, ev.Kind)
	}
	want := []Kind{KindReasoning, KindPresence, KindContent, KindReasoning, KindThought}
	if !slices.Equal(live, want) {
		t.Fatalf("live stream = %v, want %v then the notice", live, want)
	}

	stored, err := ReadJournal(id, delta-1)
	if err != nil {
		t.Fatal(err)
	}
	if got := kindsOf(stored); !slices.Equal(got, []Kind{KindPresence, KindThought, KindNotice}) {
		t.Fatalf("journal = %v, want presence, thought, notice", got)
	}
	if stored[1].Text != "Let's go" {
		t.Errorf("thought = %q, want the whole reasoning", stored[1].Text)
	}

	// A client that dropped mid-thought gets the whole of it back.
	evs, err := l.Replay(delta)
	if err != nil {
		t.Fatal(err)
	}
	if got := kindsOf(evs); !slices.Equal(got, []Kind{KindPresence, KindThought, KindNotice}) {
		t.Fatalf("replay from a delta = %v, want the thought in it", got)
	}
}

// A conversation closed mid-thought still keeps what was thought.
func TestCloseStoresTheOpenThought(t *testing.T) {
	l := journalSession(t, 64)
	ch, stop, err := l.Subscribe(Client{ID: "c"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := l.Submit("hello", nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ch, KindTurnEnd)
	id := l.Meta().ID
	since := l.Seq()
	l.emit(Event{Kind: KindReasoning, Text: "half"})
	l.Close()

	evs, err := ReadJournal(id, since)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Kind != KindThought || evs[0].Text != "half" {
		t.Fatalf("journal after close = %+v, want the open thought", evs)
	}
}

// A journal written before thoughts were stored holds every delta. It reads
// back as one thought per block, under the seq of its last delta.
func TestReadJournalJoinsLegacyDeltas(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := journalDir("old")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := `{"seq":1,"kind":"reasoning","text":"a"}
{"seq":2,"kind":"reasoning","text":"b"}
{"seq":3,"kind":"content","text":"x"}
{"seq":4,"kind":"reasoning","text":"c"}
{"seq":5,"kind":"tool_start"}
{"seq":6,"kind":"reasoning","text":"d"}
`
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	evs, err := ReadJournal("old", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 3 {
		t.Fatalf("read %+v, want three events", evs)
	}
	if got := kindsOf(evs); !slices.Equal(got, []Kind{KindThought, KindToolStart, KindThought}) {
		t.Fatalf("read %v, want thought, tool_start, thought", got)
	}
	if evs[0].Text != "abc" || evs[0].Seq != 4 || evs[2].Text != "d" {
		t.Fatalf("read %+v, want abc@4, tool_start, d", evs)
	}
	evs, err = ReadJournal("old", 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Seq != 5 {
		t.Fatalf("read from 4 = %+v, want the events after the joined thought", evs)
	}
}
