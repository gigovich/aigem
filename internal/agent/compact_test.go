package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/llm"
	"github.com/gigovich/aigem/internal/tools"
)

func usr(s string) llm.Message  { return llm.Message{Role: llm.RoleUser, Content: s} }
func asst(s string) llm.Message { return llm.Message{Role: llm.RoleAssistant, Content: s} }

func validSummary(note string) string {
	return `<summary>
1. GOAL: ` + note + `
2. KEY DECISIONS: none.
3. FILES TOUCHED: none.
4. ERRORS & FIXES: none.
5. CURRENT STATE: verified in test.
6. TODO: none.
7. OPEN QUESTIONS: none.
8. NEXT STEP: continue.
</summary>`
}

func call(id, name, args string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{ID: id, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: args}},
	}}
}

func toolRes(id, name, content string) llm.Message {
	return llm.Message{Role: llm.RoleTool, ToolCallID: id, Name: name, Content: content}
}

// sample is a representative session: system, goal, two reads of the same path,
// a list_dir, and a final answer.
func sample() []llm.Message {
	return []llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		usr("original goal"),
		call("r1", "read_file", `{"path":"a.go"}`),
		toolRes("r1", "read_file", "    1| "+strings.Repeat("AAAA", 100)),
		call("r2", "read_file", `{"path":"a.go"}`),
		toolRes("r2", "read_file", "    1| "+strings.Repeat("BBBB", 100)),
		call("l1", "list_dir", `{"path":"."}`),
		toolRes("l1", "list_dir", strings.Repeat("CCCC", 100)),
		asst("done"),
	}
}

func TestSafeBoundaryNeverOrphansToolResult(t *testing.T) {
	msgs := sample()
	for _, keep := range []int{1, 2, 3, 10} {
		b := safeBoundary(msgs, keep)
		if b < 0 || b > len(msgs) {
			t.Fatalf("keep=%d: boundary %d out of range", keep, b)
		}
		if b < len(msgs) && msgs[b].Role == llm.RoleTool {
			t.Fatalf("keep=%d: tail starts on an orphan tool result", keep)
		}
	}
}

func TestSafeBoundaryKeepsRecentMessages(t *testing.T) {
	msgs := sample() // 9 messages
	// keep=2 lands on the final tool result, so it snaps back to the owning
	// list_dir tool_use (index 6), keeping the whole group in the tail.
	if b := safeBoundary(msgs, 2); b != 6 {
		t.Fatalf("keep=2 boundary = %d, want 6 (snapped off tool result)", b)
	}
	// keep=1 lands on the trailing assistant text, which needs no snapping.
	if b := safeBoundary(msgs, 1); b != 8 {
		t.Fatalf("keep=1 boundary = %d, want 8", b)
	}
	// keepTurns larger than the history keeps everything (boundary at 0).
	if b := safeBoundary(msgs, 100); b != 0 {
		t.Fatalf("oversized keep boundary = %d, want 0", b)
	}
}

func TestEvictPreservesStructureAndDedups(t *testing.T) {
	msgs := sample()
	out, freed := evictToolResults(msgs, 4, len(msgs)) // window covers all -> only stage-2 dedup
	if len(out) != len(msgs) {
		t.Fatalf("length changed: %d -> %d", len(msgs), len(out))
	}
	for i := range out {
		if out[i].Role != msgs[i].Role {
			t.Fatalf("role at %d changed: %s -> %s", i, msgs[i].Role, out[i].Role)
		}
	}
	if freed <= 0 {
		t.Fatal("expected freed > 0 from deduping the stale read")
	}
	// r1 (older read of a.go) is elided; r2 (latest) and l1 stay verbatim.
	if !strings.HasPrefix(out[3].Content, "[output elided") {
		t.Fatalf("stale read not elided: %q", out[3].Content)
	}
	if out[5].Content != msgs[5].Content {
		t.Fatal("latest read of the path was elided")
	}
	if out[7].Content != msgs[7].Content {
		t.Fatal("list_dir result was elided despite being unique and in-window")
	}
}

func TestEvictKeepsEveryPartOfAFileReadInRanges(t *testing.T) {
	msgs := []llm.Message{
		usr("goal"),
		call("r1", "read_file", `{"path":"a.go"}`),
		toolRes("r1", "read_file", "    1| part one"),
		call("r2", "read_file", `{"path":"a.go","offset":600}`),
		toolRes("r2", "read_file", "  600| part two"),
		call("r3", "read_file", `{"path":"a.go","offset":1}`),
		toolRes("r3", "read_file", "    1| part one again"),
	}
	out, _ := evictToolResults(msgs, 4, len(msgs))
	if !strings.HasPrefix(out[2].Content, "[output elided") {
		t.Fatalf("a repeated read of the same range should be elided, got %q", out[2].Content)
	}
	if out[4].Content != "  600| part two" || out[6].Content != "    1| part one again" {
		t.Fatal("a read of another range of the same file was elided")
	}
}

func TestEvictDropsAReadOfAFileEditedSince(t *testing.T) {
	msgs := []llm.Message{
		usr("goal"),
		call("r1", "read_file", `{"path":"a.go"}`),
		toolRes("r1", "read_file", "before the edit"),
		call("e1", "edit_file", `{"path":"a.go","old_string":"x","new_string":"y"}`),
		toolRes("e1", "edit_file", "ok"),
		call("r2", "read_file", `{"path":"a.go","offset":10,"limit":5}`),
		toolRes("r2", "read_file", "after the edit"),
	}
	out, _ := evictToolResults(msgs, 4, len(msgs))
	if !strings.HasPrefix(out[2].Content, "[output elided") {
		t.Fatalf("a read made before an edit of the file should be elided, got %q", out[2].Content)
	}
	if out[6].Content != "after the edit" {
		t.Fatal("a read made after the edit was elided")
	}
}

func TestEvictDropsAReadMadeInTheSameBatchAsAnEditOfTheFile(t *testing.T) {
	msgs := []llm.Message{
		usr("goal"),
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "r1", Type: "function", Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"./a.go"}`}},
			{ID: "e1", Type: "function", Function: llm.FunctionCall{Name: "write_file", Arguments: `{"path":"a.go"}`}},
		}},
		toolRes("r1", "read_file", "old or new, nobody knows"),
		toolRes("e1", "write_file", "ok"),
	}
	out, _ := evictToolResults(msgs, 4, len(msgs))
	if !strings.HasPrefix(out[2].Content, "[output elided") {
		t.Fatalf("a read racing an edit of the same file should be elided, got %q", out[2].Content)
	}
}

func TestEvictHonorsKeepWindow(t *testing.T) {
	msgs := sample()
	out, _ := evictToolResults(msgs, 1, len(msgs)) // keep only the most recent tool result
	if !strings.HasPrefix(out[3].Content, "[output elided") ||
		!strings.HasPrefix(out[5].Content, "[output elided") {
		t.Fatal("old tool results outside the window should be elided")
	}
	if out[7].Content != msgs[7].Content {
		t.Fatal("the most recent tool result must stay verbatim")
	}
}

func TestEvictIsIdempotent(t *testing.T) {
	msgs := sample()
	out1, _ := evictToolResults(msgs, 1, len(msgs))
	out2, freed := evictToolResults(out1, 1, len(msgs))
	if freed != 0 {
		t.Fatalf("second eviction freed %d, want 0 (idempotent)", freed)
	}
	for i := range out1 {
		if out1[i].Content != out2[i].Content {
			t.Fatalf("content at %d changed on re-eviction", i)
		}
	}
}

func TestEvictProtectsTail(t *testing.T) {
	msgs := sample()
	// Protect everything from index 3 on: the only evictable tool result is the
	// first read (index 3 is protected too here), so nothing should be elided.
	out, freed := evictToolResults(msgs, 1, 3)
	if freed != 0 {
		t.Fatalf("expected nothing freed with a protected tail, freed %d", freed)
	}
	for i := range out {
		if out[i].Content != msgs[i].Content {
			t.Fatalf("protected tail mutated at %d", i)
		}
	}
}

func newCompactAgent(t *testing.T, fc *fakeClient) *Agent {
	t.Helper()
	// Compaction writes a pre-compaction backup under the state directory, so a
	// test that does not point it somewhere of its own writes into the
	// developer's real ~/.local/state/aigem.
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	reg, err := tools.NewRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return New(fc, reg, 0.3, nil, "sys")
}

func TestCompactProducesSummaryAndValidRoles(t *testing.T) {
	ag := newCompactAgent(t, &fakeClient{final: validSummary("recap")})
	ag.SetMessages(sample()[1:]) // drop the sample system; New keeps its own "sys"
	ag.SetCompaction(CompactConfig{KeepTurns: 2})

	status, err := ag.Compact(context.Background(), "keep the API shape", Events{})
	if err != nil {
		t.Fatal(err)
	}
	if status == "" {
		t.Fatal("expected a status line")
	}
	msgs := ag.Messages()
	if msgs[0].Role != llm.RoleSystem {
		t.Fatalf("system[0] not preserved: %+v", msgs[0])
	}
	if msgs[1].Role != llm.RoleUser || msgs[1].Content != "original goal" {
		t.Fatalf("goal not preserved verbatim: %+v", msgs[1])
	}
	if !strings.Contains(msgs[2].Content, "GOAL: recap") {
		t.Fatalf("summary message missing: %+v", msgs[2])
	}
	// No RoleTool may appear without a preceding assistant tool_calls.
	for i, m := range msgs {
		if m.Role == llm.RoleTool && (i == 0 || len(msgs[i-1].ToolCalls) == 0) {
			t.Fatalf("orphan tool result at %d after compaction", i)
		}
	}
}

type summaryScriptClient struct {
	outputs []string
	calls   int
}

func (c *summaryScriptClient) Stream(_ context.Context, _ []llm.Message, _ []llm.Tool, _ float64,
	_ func(llm.StreamEvent)) (llm.Message, error) {
	if c.calls >= len(c.outputs) {
		return llm.Message{Role: llm.RoleAssistant, Content: validSummary("fallback")}, nil
	}
	out := c.outputs[c.calls]
	c.calls++
	return llm.Message{Role: llm.RoleAssistant, Content: out}, nil
}

func TestCompactRetriesMalformedSummaryOnce(t *testing.T) {
	fc := &summaryScriptClient{outputs: []string{"not wrapped", validSummary("retry ok")}}
	ag := newCompactAgent(t, (*fakeClient)(nil))
	ag.client = fc
	ag.SetMessages(sample()[1:])
	ag.SetCompaction(CompactConfig{KeepTurns: 2})
	var notices []string
	status, err := ag.Compact(context.Background(), "", Events{OnNotice: func(s string) { notices = append(notices, s) }})
	if err != nil {
		t.Fatal(err)
	}
	if status == "" || fc.calls != 2 {
		t.Fatalf("expected one retry and status, calls=%d status=%q", fc.calls, status)
	}
	foundRetryNotice := false
	for _, n := range notices {
		if strings.Contains(n, "malformed") && strings.Contains(n, "retrying once") {
			foundRetryNotice = true
		}
	}
	if !foundRetryNotice {
		t.Fatalf("retry was not observable in notices: %v", notices)
	}
	if !strings.Contains(ag.Messages()[2].Content, "GOAL: retry ok") {
		t.Fatalf("retry summary not installed: %+v", ag.Messages()[2])
	}
	state, err := config.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filepath.Join(state, "sessions", "session.precompact-1.rejected-1.json"))
	if err != nil || !strings.Contains(string(saved), `"summary": "not wrapped"`) {
		t.Fatalf("the rejected summary should be saved: %s, %v", saved, err)
	}
}

func TestCompactDoesNotReplaceContextAfterMalformedRetry(t *testing.T) {
	fc := &summaryScriptClient{outputs: []string{"not wrapped", "<summary>missing sections</summary>"}}
	ag := newCompactAgent(t, (*fakeClient)(nil))
	ag.client = fc
	ag.SetMessages(sample()[1:])
	ag.SetCompaction(CompactConfig{KeepTurns: 2})
	before := ag.Messages()
	if _, err := ag.Compact(context.Background(), "", Events{}); err == nil {
		t.Fatal("expected malformed summary error")
	}
	after := ag.Messages()
	if len(after) != len(before) {
		t.Fatalf("conversation was replaced despite malformed summary: %d -> %d", len(before), len(after))
	}
	for i := range before {
		if before[i].Role != after[i].Role || before[i].Content != after[i].Content {
			t.Fatalf("message %d changed despite malformed summary\nbefore=%+v\nafter=%+v", i, before[i], after[i])
		}
	}
}

func TestBackupMessagesPrivateMode(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	if err := backupMessages("abc", 1, sample()); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(state, "aigem", "sessions", "abc.precompact-1.json")
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("backup mode = %o, want 600", got)
	}
}

func TestBackupMessagesChmodsExistingBackup(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	p := filepath.Join(state, "aigem", "sessions", "abc.precompact-1.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := backupMessages("abc", 1, sample()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("overwritten backup mode = %o, want 600", got)
	}
}

func TestMaybeCompactTriggersByPressure(t *testing.T) {
	ag := newCompactAgent(t, &fakeClient{final: validSummary("x")})
	ag.SetMessages(sample()[1:])

	// Below threshold: no-op (no summary spliced in).
	ag.SetCompaction(CompactConfig{Auto: true, CtxSize: 1 << 20, Summarize: true, EvictAtPct: 50, KeepTurns: 10,
		KeepTools: 4})
	before := len(ag.Messages())
	ag.maybeCompact(context.Background(), Events{})
	if got := len(ag.Messages()); got != before {
		t.Fatalf("low-pressure maybeCompact changed history: %d -> %d", before, got)
	}

	// Tiny window forces high pressure -> summarization runs.
	ag.SetCompaction(CompactConfig{Auto: true, CtxSize: 10, Summarize: true, EvictAtPct: 50, KeepTurns: 2,
		KeepTools: 4})
	var notices []string
	onNotice := func(s string) { notices = append(notices, s) }
	ag.maybeCompact(context.Background(), Events{OnNotice: onNotice})
	if len(notices) == 0 || !strings.Contains(notices[0], "of the window, auto-compacting") {
		t.Fatalf("an automatic compaction should say why it ran, got %q", notices)
	}
	found := false
	for _, m := range ag.Messages() {
		if strings.Contains(m.Content, "GOAL: x") {
			found = true
		}
	}
	if !found {
		t.Fatal("high-pressure maybeCompact did not summarize")
	}
}

func TestFitContextEvictsOversizedTail(t *testing.T) {
	ag := newCompactAgent(t, &fakeClient{})
	ag.SetMessages([]llm.Message{
		usr("goal"),
		call("a", "grep", `{"pattern":"x"}`),
		toolRes("a", "grep", strings.Repeat("O", 400000)), // old, evictable
		call("b", "grep", `{"pattern":"y"}`),
		toolRes("b", "grep", strings.Repeat("N", 4000)), // recent, must survive
	})
	const ctxSize = 50000
	ag.SetCompaction(CompactConfig{CtxSize: ctxSize})

	ag.fitContext(context.Background(), Events{})

	msgs := ag.Messages()
	if !strings.HasPrefix(msgs[3].Content, "[output elided") {
		t.Fatalf("old oversized tool result not evicted: %q", msgs[3].Content[:40])
	}
	if msgs[5].Content != strings.Repeat("N", 4000) {
		t.Fatal("the most recent tool result must be kept verbatim")
	}
	if got, budget := ag.accurateTokens(context.Background()), fitAt(ctxSize); got > budget {
		t.Fatalf("still over budget after fit: %d > %d", got, budget)
	}
}

func TestFitContextTruncatesAsLastResort(t *testing.T) {
	ag := newCompactAgent(t, &fakeClient{})
	// A single giant non-tool message cannot be evicted; it must be truncated.
	ag.SetMessages([]llm.Message{usr(strings.Repeat("Z", 400000))})
	const ctxSize = 50000
	ag.SetCompaction(CompactConfig{CtxSize: ctxSize})

	ag.fitContext(context.Background(), Events{})

	msgs := ag.Messages()
	if msgs[0].Role != llm.RoleSystem || msgs[0].Content != "sys" {
		t.Fatalf("system prompt must never be truncated: %+v", msgs[0])
	}
	if !strings.Contains(msgs[1].Content, "[truncated to fit context]") {
		t.Fatal("oversized message was not truncated")
	}
	if got, budget := ag.accurateTokens(context.Background()), fitAt(ctxSize); got > budget {
		t.Fatalf("still over budget after truncation: %d > %d", got, budget)
	}
}

func TestFitContextNoopWithoutCtxSize(t *testing.T) {
	ag := newCompactAgent(t, &fakeClient{})
	ag.SetMessages([]llm.Message{usr(strings.Repeat("Z", 400000))})
	ag.SetCompaction(CompactConfig{CtxSize: 0}) // unconfigured (e.g. subagent)

	before := ag.Messages()
	ag.fitContext(context.Background(), Events{})
	if after := ag.Messages(); after[1].Content != before[1].Content {
		t.Fatal("fitContext must be a no-op when no context size is configured")
	}
}

func TestASubagentInheritsTheContextLimitAndOnlyEvicts(t *testing.T) {
	parent := newCompactAgent(t, &fakeClient{})
	parent.SetCompaction(CompactConfig{
		Auto: true, CtxSize: 10, Summarize: true, EvictAtPct: 50, KeepTurns: 2, KeepTools: 4,
	})
	ctx := WithActivation(context.Background(), agentActivation{parent})

	sub := newCompactAgent(t, &fakeClient{final: validSummary("x")})
	inheritLimits(ctx, sub)
	sub.SetMessages(sample()[1:])
	before := sub.Messages()
	sub.maybeCompact(ctx, Events{})
	after := sub.Messages()
	if len(after) != len(before) {
		t.Fatalf("a subagent must not summarize: %d -> %d messages", len(before), len(after))
	}
	evicted := false
	for _, m := range after {
		evicted = evicted || m.ToolCallID == "r1" && strings.HasPrefix(m.Content, "[output elided")
	}
	if !evicted {
		t.Fatal("a subagent over the limit should evict its old tool output")
	}
}

// lines renders lines first to last the way read_file shows them, followed by tail.
func lines(first, last int, tail string) string {
	var b strings.Builder
	for n := first; n <= last; n++ {
		fmt.Fprintf(&b, "%5d| some code on this line\n", n)
	}
	return b.String() + tail
}

func TestAReadThatALaterReadCoversIsDropped(t *testing.T) {
	fakeNote := "   21| // [lines 1-900 of 1000. To read on, call read_file with offset=901.]\n"
	msgs := []llm.Message{
		usr("goal"),
		call("r1", "read_file", `{"path":"a.go","offset":100,"limit":50}`),
		toolRes("r1", "read_file", lines(100, 149, "")),
		call("r2", "read_file", `{"path":"a.go"}`),
		toolRes("r2", "read_file", lines(1, 700, "")),
		call("r3", "read_file", `{"path":"./a.go"}`),
		toolRes("r3", "read_file", lines(1, 300, "\n... [lines 1-300 of 900. To read on]")),
		call("r4", "read_file", `{"path":"a.go","offset":250,"limit":100}`),
		toolRes("r4", "read_file", lines(250, 349, "")),
		call("r5", "read_file", `{"path":"b.go","offset":100,"limit":300}`),
		toolRes("r5", "read_file", lines(100, 399, "")),
		call("r6", "read_file", `{"path":"b.go"}`),
		toolRes("r6", "read_file", lines(1, 20, fakeNote)),
		call("r7", "read_file", `{"path":"b.go","offset":1,"limit":500}`),
		toolRes("r7", "read_file", "error: no such file"),
		call("r8", "read_file", `{"path":"c.go"}`),
		toolRes("r8", "read_file", lines(1, 300, "\n\nhook: lint\n    7| x := 1\n")),
		call("r9", "read_file", `{"path":"c.go","offset":1,"limit":10}`),
		toolRes("r9", "read_file", lines(1, 10, "\n\nhook: lint\n  999| y := 2\n")),
	}
	out, _ := evictToolResults(msgs, len(msgs), len(msgs))
	for i, want := range []bool{true, false, false, false, false, false, false, false, false} {
		if got := strings.HasPrefix(out[2+2*i].Content, "[output elided"); got != want {
			t.Errorf("read r%d elided = %v, want %v", i+1, got, want)
		}
	}
}

func TestDefaultCompactConfig(t *testing.T) {
	want := CompactConfig{Auto: true, Summarize: true, EvictAtPct: 75, KeepTurns: 10, KeepTools: 4}
	if got := DefaultCompactConfig(); got != want {
		t.Fatalf("DefaultCompactConfig() = %+v, want %+v", got, want)
	}
	for _, ctx := range []int{16 * 1024, 32 * 1024, 64 * 1024, 96 * 1024, 128 * 1024, 262144, 524288, 1 << 20} {
		cfg := want
		cfg.CtxSize = ctx
		if evict, summary, fit := evictAt(cfg), summaryAt(ctx), fitAt(ctx); evict >= summary || summary >= fit {
			t.Errorf("window %d: evict %d, summary %d, fit %d are out of order", ctx, evict, summary, fit)
		}
	}
	if got := evictAt(CompactConfig{CtxSize: 128 * 1024, EvictAtPct: 75}); got != 128*1024*75/100 {
		t.Errorf("eviction on a 128k window at %d, want 75%%", got)
	}
}

func TestASmallWindowEvictsBeforeItSummarizes(t *testing.T) {
	msgs := []llm.Message{usr("goal")}
	for i := range 10 {
		id := fmt.Sprint("l", i)
		msgs = append(msgs, call(id, "list_dir", fmt.Sprintf(`{"path":"%d"}`, i)),
			toolRes(id, "list_dir", strings.Repeat("x", 2800)))
	}
	ag := newCompactAgent(t, &fakeClient{})
	ag.SetMessages(msgs)
	cfg := DefaultCompactConfig()
	cfg.CtxSize = 16 * 1024
	ag.SetCompaction(cfg)
	if used := ag.accurateTokens(context.Background()); used*100/cfg.CtxSize < 66 || used >= summaryAt(cfg.CtxSize) {
		t.Fatalf("the test needs a context between 66%% and the summary, got %d of %d", used, cfg.CtxSize)
	}
	ag.maybeCompact(context.Background(), Events{})
	if !slices.ContainsFunc(ag.Messages(), func(m llm.Message) bool {
		return strings.HasPrefix(m.Content, "[output elided")
	}) {
		t.Fatal("a 16k window below the summary did not evict")
	}
}

func TestTheDefaultToolTailOfFullReadsFitsBelowTheSummary(t *testing.T) {
	var tail []llm.Message
	for i := range DefaultCompactConfig().KeepTools {
		id := fmt.Sprint("r", i)
		tail = append(tail, call(id, "read_file", `{"path":"a.go"}`), toolRes(id, "read_file", strings.Repeat("x", 40*1024)))
	}
	if got, limit := estimateAll(tail), summaryAt(131072); got >= limit {
		t.Fatalf("%d full reads estimate %d tokens, not below the summary at %d", len(tail)/2, got, limit)
	}
}

func TestTheSummaryComesAReserveBelowTheWindowAndTheHardTrimAfterIt(t *testing.T) {
	for _, ctx := range []int{16 * 1024, 32 * 1024, 64 * 1024, 98304, 128 * 1024, 1 << 20} {
		cfg := DefaultCompactConfig()
		cfg.CtxSize = ctx
		evict, summary, fit := evictAt(cfg), summaryAt(ctx), fitAt(ctx)
		if evict >= summary || summary >= fit || fit >= ctx {
			t.Errorf("window %d: evict %d, summary %d, fit %d are out of order", ctx, evict, summary, fit)
		}
	}
	if got := summaryAt(98304); got != 98304-16*1024 {
		t.Errorf("summary on a 96k window at %d, want the 16k reserve", got)
	}
	if fit := fitAt(98304); fit+8192 > 98304-4*1024 {
		t.Errorf("hard trim at %d leaves no room for an 8k reply and a margin", fit)
	}
}

func TestTheHardTrimCutsTheGoalOnlyWhenNothingElseIsLeft(t *testing.T) {
	ag := newCompactAgent(t, &fakeClient{})
	goal := strings.Repeat("G", 4000)
	ag.SetMessages([]llm.Message{usr(goal), asst(strings.Repeat("A", 1000))})
	ag.halveLargest()
	if msgs := ag.Messages(); msgs[1].Content != goal || len(msgs[2].Content) >= 1000 {
		t.Fatal("the goal was cut while another message could be")
	}
	ag.SetMessages([]llm.Message{usr(goal), asst("ok")})
	if !ag.halveLargest() || ag.Messages()[1].Content == goal {
		t.Fatal("the goal must still be cut when it is the only large message")
	}
}

func TestAnEvictionGoesDeepSoItIsRare(t *testing.T) {
	msgs := []llm.Message{usr("goal")}
	for i := range 10 {
		id := fmt.Sprint("l", i)
		msgs = append(msgs, call(id, "list_dir", fmt.Sprintf(`{"path":"%d"}`, i)),
			toolRes(id, "list_dir", strings.Repeat("x", 4000)))
	}
	ag := newCompactAgent(t, &fakeClient{})
	ag.SetMessages(msgs)
	ag.SetCompaction(CompactConfig{Auto: true, CtxSize: 22000, EvictAtPct: 65, KeepTurns: 2, KeepTools: 8})
	ag.maybeCompact(context.Background(), Events{})
	evicted := 0
	for _, m := range ag.Messages() {
		if m.Role == llm.RoleTool && strings.HasPrefix(m.Content, "[output elided") {
			evicted++
		}
	}
	if evicted != 9 {
		t.Fatalf("evicted %d of 10 tool results, want all but the newest", evicted)
	}
}

func TestEvictionKeepsReasoningAndTheSummaryReadsIt(t *testing.T) {
	msgs := sample()
	msgs[2].ReasoningContent = "pondering the README"
	out, _ := evictToolResults(msgs, 0, len(msgs))
	if out[2].ReasoningContent != msgs[2].ReasoningContent {
		t.Fatal("eviction must keep the reasoning: dropping it rewrites a cached prompt")
	}
	if !strings.Contains(renderTranscript(msgs), "ASSISTANT THOUGHT:\npondering the README") {
		t.Fatal("the summary transcript should carry the reasoning")
	}
}

type replayingClient struct{ *fakeClient }

func (replayingClient) ReplaysReasoning() bool { return true }

func TestASelfHostedServerIsOnlySummarized(t *testing.T) {
	msgs := []llm.Message{usr("goal")}
	for i := range 10 {
		id := fmt.Sprint("l", i)
		msgs = append(msgs, call(id, "list_dir", fmt.Sprintf(`{"path":"%d"}`, i)),
			toolRes(id, "list_dir", strings.Repeat("x", 4000)))
	}
	for _, c := range []struct{ replays, summarize, evicts bool }{
		{false, true, true}, {true, true, false}, {true, false, true},
	} {
		ag := newCompactAgent(t, &fakeClient{})
		if c.replays {
			ag.client = llm.NewRetrying(replayingClient{&fakeClient{}}, 2)
		}
		ag.SetMessages(msgs)
		ag.SetCompaction(CompactConfig{Auto: true, CtxSize: 24000, Summarize: c.summarize, EvictAtPct: 65,
			KeepTurns: 2, KeepTools: 8})
		ag.maybeCompact(context.Background(), Events{})
		evicted := slices.ContainsFunc(ag.Messages(), func(m llm.Message) bool {
			return strings.HasPrefix(m.Content, "[output elided")
		})
		if evicted != c.evicts {
			t.Fatalf("%+v: evicted=%v", c, evicted)
		}
	}
}

func TestTruncationDropsTheLargestReasoning(t *testing.T) {
	a := &Agent{messages: []llm.Message{
		{Role: llm.RoleSystem, Content: "sys"},
		usr("goal"),
		{Role: llm.RoleAssistant, Content: "short", ReasoningContent: strings.Repeat("think ", 100)},
	}}
	if !a.halveLargest() || a.messages[2].ReasoningContent != "" || a.messages[2].Content != "short" {
		t.Fatalf("the reasoning should go first: %+v", a.messages[2])
	}
}

func TestSummarySectionsMatchInAnyMarkup(t *testing.T) {
	md := strings.NewReplacer("3. FILES TOUCHED:", "### Files touched", "8. NEXT STEP:", "**Next step**").
		Replace(validSummary("x"))
	if err := validateSummary(md); err != nil {
		t.Fatalf("a summary with markdown headings should pass: %v", err)
	}
	if validateSummary(strings.Replace(validSummary("x"), "FILES TOUCHED:", "", 1)) == nil {
		t.Fatal("a summary without a section must still fail")
	}
}
