package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/hooks"
	"github.com/gigovich/aigem/internal/llm"
	"github.com/gigovich/aigem/internal/session"
	"github.com/gigovich/aigem/internal/tools"
)

// CompactConfig controls automatic context compaction. The zero value disables
// auto-compaction (Auto is false); manual Compact still works regardless.
type CompactConfig struct {
	Auto       bool // enable auto-compaction in Run
	CtxSize    int  // model context window in tokens (pressure denominator)
	Summarize  bool // stage 3 at summaryAt; off for a subagent, which only evicts
	EvictAtPct int  // tool-result eviction trigger (stage 1+2)
	KeepTurns  int  // recent user turns kept verbatim across summarization
	KeepTools  int  // recent tool results kept verbatim during eviction
}

// summaryAt is where a conversation is summarized: a reserve below the window, so one more round
// of tool output and the reply still fit, rather than a share of it, which leaves a small window
// too little room and a large one too much. The reserve never takes more than a quarter of a small
// window.
func summaryAt(ctxSize int) int { return ctxSize - min(max(16*1024, ctxSize*15/100), ctxSize/4) }

// fitAt is the most a request may hold: the rest of the window (12k or 1/8 of it, at most 15%)
// holds the reply (8192 tokens by default) and a margin. It is always above summaryAt.
func fitAt(ctxSize int) int { return ctxSize - min(max(12*1024, ctxSize/8), ctxSize*15/100) }

// evictAt is where tool results are evicted: EvictAtPct, but at least a tenth of the window below
// summaryAt, so a small window evicts before it summarizes.
func evictAt(cfg CompactConfig) int {
	return min(cfg.CtxSize*cfg.EvictAtPct/100, summaryAt(cfg.CtxSize)-cfg.CtxSize/10)
}

// DefaultCompactConfig returns the built-in policy used when no flags override
// it: thresholds for a large window.
func DefaultCompactConfig() CompactConfig {
	return CompactConfig{
		Auto:       true,
		Summarize:  true,
		EvictAtPct: 75,
		KeepTurns:  10,
		KeepTools:  4,
	}
}

// elidedToolResult replaces an evicted tool output. The tool_use stays intact,
// so the model still knows the call happened and can re-run it.
func elidedToolResult(name string) string {
	if name == "" {
		return "[output elided to save context - re-run the tool to retrieve it]"
	}
	return fmt.Sprintf("[output elided to save context - re-run %s to retrieve it]", name)
}

// firstUserIndex returns the index of the original goal (first RoleUser message),
// or -1 if there is none.
func firstUserIndex(msgs []llm.Message) int {
	for i, m := range msgs {
		if m.Role == llm.RoleUser {
			return i
		}
	}
	return -1
}

// safeBoundary returns the index where the verbatim tail starts: keep the last
// keepTurns messages, then pull the boundary back off any RoleTool message so a
// tool result is never stranded from the assistant tool_use that produced it
// (invariants 3 and 4). Counting messages (not user turns) keeps a long
// single-turn session - one prompt, many tool rounds - compactable too.
func safeBoundary(msgs []llm.Message, keepTurns int) int {
	if keepTurns < 1 {
		keepTurns = 1
	}
	b := len(msgs) - keepTurns
	if b < 0 {
		b = 0
	}
	for b > 0 && msgs[b].Role == llm.RoleTool {
		b--
	}
	return b
}

type fileRead struct {
	path string
	at   int
}

// fileCalls returns each read_file call by tool_call ID, with its path and the index of the message
// that made it, and the index of the last message that edits or writes each path.
func fileCalls(msgs []llm.Message) (map[string]fileRead, map[string]int) {
	reads, edited := map[string]fileRead{}, map[string]int{}
	for i, m := range msgs {
		for _, tc := range m.ToolCalls {
			var a struct {
				Path   string `json:"path"`
				Offset int    `json:"offset"`
				Limit  int    `json:"limit"`
			}
			if json.Unmarshal([]byte(tc.Function.Arguments), &a) != nil || a.Path == "" {
				continue
			}
			p := filepath.Clean(a.Path)
			switch tc.Function.Name {
			case "read_file":
				reads[tc.ID] = fileRead{path: p, at: i}
			case "edit_file", "write_file":
				edited[p] = i
			}
		}
	}
	return reads, edited
}

// evictToolResults performs stage 1 (drop tool outputs older than the keepTools
// window) and stage 2 (drop every read_file output a later read of the same file
// covers, and every read of a path edited since). Results at index
// >= protectFrom are kept verbatim, so the recent verbatim tail is never
// touched. It returns a new slice and an estimate of the characters freed;
// message structure is preserved (only RoleTool.Content changes), so every
// invariant holds. Already-elided results are left untouched.
func evictToolResults(msgs []llm.Message, keepTools, protectFrom int) ([]llm.Message, int) {
	if keepTools < 0 {
		keepTools = 0
	}
	var toolIdx []int
	for i, m := range msgs {
		if m.Role == llm.RoleTool {
			toolIdx = append(toolIdx, i)
		}
	}
	keepFrom := len(toolIdx) - keepTools

	reads, edited := fileCalls(msgs)
	covered := coveredReads(msgs, reads)

	out := make([]llm.Message, len(msgs))
	copy(out, msgs)
	freed := 0
	for pos, i := range toolIdx {
		if i >= protectFrom {
			continue
		}
		r, isRead := reads[out[i].ToolCallID]
		at, wasEdited := edited[r.path]
		staleRead := covered[i] || isRead && wasEdited && at >= r.at
		oldResult := pos < keepFrom
		if !staleRead && !oldResult {
			continue
		}
		elided := elidedToolResult(out[i].Name)
		if out[i].Content == elided {
			continue
		}
		freed += len(out[i].Content) - len(elided)
		out[i].Content = elided
	}
	if freed < 0 {
		freed = 0
	}
	return out, freed
}

// coveredReads returns the indexes of read_file results whose lines a later read of the same file
// shows too.
func coveredReads(msgs []llm.Message, reads map[string]fileRead) map[int]bool {
	type shown struct {
		path        string
		first, last int
	}
	var later []shown
	out := map[int]bool{}
	for i := len(msgs) - 1; i >= 0; i-- {
		r, ok := reads[msgs[i].ToolCallID]
		if msgs[i].Role != llm.RoleTool || !ok {
			continue
		}
		first, last, ok := tools.ShownLines(msgs[i].Content)
		if !ok {
			continue
		}
		out[i] = slices.ContainsFunc(later, func(n shown) bool {
			return n.path == r.path && n.first <= first && n.last >= last
		})
		later = append(later, shown{r.path, first, last})
	}
	return out
}

// summaryPrompt is the instruction handed to the model for stage-3 summarization.
const summaryPrompt = `You are compacting a coding-agent session so work continues in a fresh context
where the raw history above is discarded and replaced by your summary. Maximize
recall: capture every fact needed to continue without the original. Quote key
phrases, identifiers, and paths directly. Do NOT call tools; output text only.

Produce exactly these sections, wrapped in <summary></summary>:
1. GOAL: the user's original request and refinements, quoted where possible.
2. KEY DECISIONS: design/architecture choices and the reason for each.
3. FILES TOUCHED: each path read/edited, its state (created/edited/pending),
   key symbols.
4. ERRORS & FIXES: each error and how it was resolved, or that it is still open.
5. CURRENT STATE: what is done, and how each part was verified (the command
   and its result) or that it is not verified yet.
6. TODO: outstanding tasks as a priority-ordered checklist.
7. OPEN QUESTIONS: unresolved decisions / needs user input.
8. NEXT STEP: the single concrete next action.`

// summarize runs stage 3: it renders toSummarize (a contiguous slice of the live
// history) into a plain-text transcript and asks the model to summarize it, with
// tools disabled so a local model does not try to act. The history is flattened
// rather than replayed as structured messages because many llama.cpp builds
// reject assistant tool_calls / role:tool messages when the request declares no
// tools - exactly the long, tool-heavy sessions compaction targets. The returned
// message is a RoleUser carrying the <summary> block, ready to insert after the
// goal.
func summarize(ctx context.Context, client streamer, temp float64, toSummarize []llm.Message,
	instructions string, reject func(body string, err error), ev Events) (llm.Message, error) {
	sys := summaryPrompt
	if instructions = strings.TrimSpace(instructions); instructions != "" {
		sys += "\n\nUser-requested preservation: " + instructions
	}
	req := []llm.Message{
		{Role: llm.RoleSystem, Content: sys},
		{Role: llm.RoleUser, Content: "Here is the session transcript to compact:\n\n" +
			renderTranscript(toSummarize) +
			"\n\nProduce the <summary> now, following the section structure exactly."},
	}
	body, err := requestSummary(ctx, client, temp, req, reject)
	if err == nil {
		return llm.Message{Role: llm.RoleUser, Content: "[conversation summary]\n" + body}, nil
	}
	notice(ev, "compaction summary malformed - retrying once: "+err.Error())
	req = append(req, llm.Message{Role: llm.RoleUser, Content: "The previous compaction summary was malformed: " + err.Error() + "\n\nRetry once. Output exactly one <summary>...</summary> block with all required section headings and no text outside the tags."})
	body, err = requestSummary(ctx, client, temp, req, reject)
	if err != nil {
		return llm.Message{}, fmt.Errorf("compaction: malformed summary after retry: %w", err)
	}
	return llm.Message{Role: llm.RoleUser, Content: "[conversation summary]\n" + body}, nil
}

func requestSummary(ctx context.Context, client streamer, temp float64, req []llm.Message,
	reject func(body string, err error)) (string, error) {
	msg, err := client.Stream(ctx, req, nil, temp, func(llm.StreamEvent) {})
	if err != nil {
		return "", err
	}
	body := strings.TrimSpace(msg.Content)
	if err := validateSummary(body); err != nil {
		reject(body, err)
		return "", err
	}
	return body, nil
}

// requiredSummarySections are matched in any case and markup: deep in a long context a model may
// write "### Files touched" for "FILES TOUCHED:", and a retry costs minutes on a local one.
var requiredSummarySections = []string{
	"GOAL", "KEY DECISIONS", "FILES TOUCHED", "ERRORS & FIXES",
	"CURRENT STATE", "TODO", "OPEN QUESTIONS", "NEXT STEP",
}

func validateSummary(body string) error {
	body = strings.TrimSpace(body)
	if body == "" {
		return fmt.Errorf("model returned an empty summary")
	}
	if !strings.HasPrefix(body, "<summary>") || !strings.HasSuffix(body, "</summary>") {
		return fmt.Errorf("summary must be wrapped in exactly one <summary>...</summary> block")
	}
	inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(body, "<summary>"), "</summary>"))
	if inner == "" {
		return fmt.Errorf("summary block is empty")
	}
	if strings.Contains(inner, "<summary>") || strings.Contains(inner, "</summary>") {
		return fmt.Errorf("summary must contain exactly one <summary> block")
	}
	upper := strings.ToUpper(inner)
	for _, section := range requiredSummarySections {
		if !strings.Contains(upper, section) {
			return fmt.Errorf("summary missing required section %q", section)
		}
	}
	return nil
}

// renderTranscript flattens a message slice into a readable plain-text transcript
// (role-tagged turns, with tool calls and their results inlined) so it can be fed
// to the summarizer as a single user message.
func renderTranscript(msgs []llm.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case llm.RoleUser:
			content := m.Content
			if len(m.Images) > 0 {
				content += fmt.Sprintf("\n[attached images: %d]", len(m.Images))
			}
			fmt.Fprintf(&b, "USER:\n%s\n\n", content)
		case llm.RoleAssistant:
			if r := strings.TrimSpace(m.ReasoningContent); r != "" {
				fmt.Fprintf(&b, "ASSISTANT THOUGHT:\n%s\n\n", r)
			}
			if c := strings.TrimSpace(m.Content); c != "" {
				fmt.Fprintf(&b, "ASSISTANT:\n%s\n\n", c)
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "ASSISTANT called %s(%s)\n\n", tc.Function.Name, tc.Function.Arguments)
			}
		case llm.RoleTool:
			fmt.Fprintf(&b, "TOOL RESULT (%s):\n%s\n\n", m.Name, m.Content)
		case llm.RoleSystem:
			fmt.Fprintf(&b, "SYSTEM:\n%s\n\n", m.Content)
		}
	}
	return strings.TrimSpace(b.String())
}

// backupMessages writes the pre-compaction history to
// <state>/sessions/<id>.precompact-<n>.json so detail stays recoverable. A
// missing session id falls back to "session". Failures are returned, not fatal.
func backupMessages(sessionID string, n int, msgs []llm.Message) error {
	return writeBackup(sessionID, strconv.Itoa(n), msgs)
}

// writeBackup writes v as <state>/sessions/<id>.precompact-<name>.json.
func writeBackup(sessionID, name string, v any) error {
	base, err := config.StateDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(base, "sessions")
	// 0700, matching internal/session, which creates this same directory:
	// whichever runs first sets the mode, so disagreeing would make the
	// permissions depend on the order of two unrelated code paths.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Guard against a crafted session id escaping the backups directory: only the
	// final path element is used, and any separators leave it as "session".
	// The same shapes internal/session.pathFor refuses, so the two guards on this
	// one directory do not disagree about what an id is.
	if sessionID = filepath.Base(sessionID); sessionID == "" || sessionID == "." ||
		sessionID == ".." || sessionID == string(filepath.Separator) {
		sessionID = "session"
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, sessionID+session.PrecompactMarker+name+".json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// SetCompaction installs the auto-compaction policy. Call before Run.
func (a *Agent) SetCompaction(cfg CompactConfig) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.compact = cfg
}

// SetSessionID records the session id used to name pre-compaction backups.
func (a *Agent) SetSessionID(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessionID = id
}

// servedPrompt is the prompt size the provider reported for a call, with the number and byte size
// of the messages it sent. It holds while those messages are unchanged: an eviction, a summary or
// a trim rewrites them, and the count falls back to estimates until the next call.
type servedPrompt struct {
	tokens, msgs, bytes int
	model               string
}

// promptBytes is the size of the messages' text, plus their image count so an image that comes
// or goes changes it too.
func promptBytes(ms []llm.Message) int {
	n := 0
	for _, m := range ms {
		n += len(m.Content) + len(m.ReasoningContent) + len(m.Name) + len(m.Images)
		for _, tc := range m.ToolCalls {
			n += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
	}
	return n
}

// modelRef names the model behind the client, so a count from another model is not reused.
func (a *Agent) modelRef() string {
	if m, ok := a.client.(interface{ Model() llm.ModelInfo }); ok {
		return m.Model().Ref()
	}
	return ""
}

// estimateAll estimates a conversation without the provider's count.
func estimateAll(ms []llm.Message) int {
	n := 0
	for _, m := range ms {
		n += estimateTokens(m)
	}
	return n
}

// countTokens is the size of the next request: the provider's count of the last one while it
// holds, plus count for each message after it; else count for all of them plus the tool schemas.
func (a *Agent) countTokens(count func(llm.Message) int) int {
	from, total := 0, a.toolTokens
	if s := a.served; s.tokens > 0 && s.msgs <= len(a.messages) && s.model == a.modelRef() &&
		promptBytes(a.messages[:s.msgs]) == s.bytes {
		from, total = s.msgs, s.tokens
	}
	for _, m := range a.messages[from:] {
		total += count(m)
	}
	return total
}

// estimateTokens guesses a message's tokens without a tokenizer. Measured on qwen: tool output
// (code with line numbers, grep hits) is about 2.5 bytes a token, code 3.3, prose 4 and more.
func estimateTokens(m llm.Message) int {
	n := len(messageText(m))
	if m.Role == llm.RoleTool {
		n = n * 2 / 5
	} else {
		n /= 3
	}
	return n + len(m.Images)*ImageTokenEstimate
}

// tokenize returns an accurate token count for a message, using the llama-server
// tokenizer when the client has one and caching per-text counts (message
// content is immutable). Without a tokenizer it estimates.
func (a *Agent) tokenize(ctx context.Context, m llm.Message) int {
	text := messageText(m)
	tok, ok := a.client.(tokenizer)
	if text == "" || !ok {
		return estimateTokens(m)
	}
	a.mu.Lock()
	if a.tokCache == nil {
		a.tokCache = map[string]int{}
	}
	if n, hit := a.tokCache[text]; hit {
		a.mu.Unlock()
		return n + len(m.Images)*ImageTokenEstimate
	}
	a.mu.Unlock()
	n, err := tok.Tokenize(ctx, text)
	if err != nil {
		return estimateTokens(m)
	}
	a.mu.Lock()
	// Bound the cache: a very long, repeatedly-compacted session would otherwise
	// retain token counts for messages no longer in context. Clearing wholesale
	// is fine - the live messages are re-tokenized cheaply on the next pass.
	if len(a.tokCache) >= maxTokCacheEntries {
		a.tokCache = map[string]int{}
	}
	a.tokCache[text] = n
	a.mu.Unlock()
	return n + len(m.Images)*ImageTokenEstimate
}

// maxTokCacheEntries bounds the per-message token-count cache.
const maxTokCacheEntries = 4096

// tokenizer is the optional accurate-counting capability of the LLM client.
type tokenizer interface {
	Tokenize(ctx context.Context, text string) (int, error)
}

// ImageTokenEstimate is the flat per-image token cost used everywhere the
// conversation size is estimated. Vision models bill an image at roughly this
// many tokens regardless of file size; counting its base64 payload as text
// (megabytes -> "millions of tokens") would put any thread with a photo
// permanently over budget and shred its history through eviction.
const ImageTokenEstimate = 1600

// accurateTokens is countTokens at a decision point, where a tokenizer's exact count is worth a
// request.
func (a *Agent) accurateTokens(ctx context.Context) int {
	return a.countTokens(func(m llm.Message) int { return a.tokenize(ctx, m) })
}

// messageText flattens a message to the text that contributes to its token
// count: content, name, and any tool-call name+arguments. Images are counted
// separately at ImageTokenEstimate each, never by their base64 size.
func messageText(m llm.Message) string {
	var b strings.Builder
	b.WriteString(m.Content)
	b.WriteString(m.ReasoningContent)
	b.WriteString(m.Name)
	for _, tc := range m.ToolCalls {
		b.WriteString(tc.Function.Name)
		b.WriteString(tc.Function.Arguments)
	}
	return b.String()
}

// maybeCompact runs the auto-compaction cascade at a clean turn boundary. It is
// a no-op when auto-compaction is off, without a context size, or below the
// eviction threshold. Eviction (stage 1+2) runs at evictAt; summarization
// (stage 3) runs at summaryAt, unless it is off, as for a subagent.
func (a *Agent) maybeCompact(ctx context.Context, ev Events) {
	a.mu.Lock()
	cfg := a.compact
	a.mu.Unlock()
	if !cfg.Auto || cfg.CtxSize <= 0 {
		return
	}
	used := a.accurateTokens(ctx)
	switch {
	case cfg.Summarize && used >= summaryAt(cfg.CtxSize):
		if _, err := a.compactNow(ctx, "", "auto", ev); err != nil {
			notice(ev, "auto-compaction failed: "+err.Error())
		}
	case cfg.Summarize && llm.ReplaysReasoning(a.client):
		// eviction would rewrite the server's cached prompt: wait for the summary
	case cfg.EvictAtPct > 0 && used >= evictAt(cfg):
		// Protect the recent verbatim tail: only evict results before the boundary.
		boundary := safeBoundary(a.messages, cfg.KeepTurns)
		newMsgs, freed := evictToolResults(a.messages, cfg.KeepTools, boundary)
		// Each eviction makes the server read the whole prompt again, so it goes on past the recent tool
		// results, all but the newest, until the next one is far off.
		if used-freed*2/5 > evictAt(cfg)-cfg.CtxSize*evictDepthPct/100 {
			newMsgs, freed = evictToolResults(a.messages, 1, boundary)
		}
		if freed > 0 {
			a.messages = newMsgs
			notice(ev, fmt.Sprintf("compacting context: evicted ~%d tokens of old tool output", freed*2/5))
			a.reportUsage(ev)
		}
	}
}

// evictDepthPct is how far below evictAt an eviction tries to bring the context.
const evictDepthPct = 15

// fitContext is the hard backstop that guarantees the next request fits the
// model context window. maybeCompact's cascade protects a recent
// verbatim tail, so a single oversized tool result landing in that tail can
// still push the request past the window. This runs immediately before every
// model call and will evict, then as a last resort truncate, until the
// conversation fits. It is a no-op when no context size is configured, matching
// maybeCompact; a subagent inherits its parent's.
func (a *Agent) fitContext(ctx context.Context, ev Events) {
	a.mu.Lock()
	ctxSize := a.compact.CtxSize
	a.mu.Unlock()
	if ctxSize <= 0 {
		return
	}
	budget := fitAt(ctxSize)
	if a.accurateTokens(ctx) <= budget {
		return
	}
	// Stage 1: evict every tool result but the most recent, across the whole
	// history - ignoring the keep-recent window maybeCompact would protect.
	a.messages, _ = evictToolResults(a.messages, 1, len(a.messages))
	if a.accurateTokens(ctx) <= budget {
		notice(ev, "trimmed old tool output to fit the context window")
		a.reportUsage(ev)
		return
	}
	// Stage 2: still over - hard-truncate the largest message contents until the
	// conversation fits. Lossy, but it prevents a guaranteed server rejection.
	if a.truncateLargest(ctx, budget) {
		notice(ev, "truncated oversized content to fit the context window")
		a.reportUsage(ev)
	}
}

// overflowPct is the share of the window a conversation the server refused as too long is cut to.
const overflowPct = 70

// shrinkAfterOverflow cuts the conversation back after the server refused it as too long: every
// tool result but the newest goes, the largest content is halved, and the largest contents go on
// being halved until it is under overflowPct. The first halving does not trust the count, which the
// server has just shown to be low.
func (a *Agent) shrinkAfterOverflow(ctx context.Context, ev Events) {
	a.mu.Lock()
	ctxSize := a.compact.CtxSize
	a.mu.Unlock()
	a.messages, _ = evictToolResults(a.messages, 1, len(a.messages))
	a.halveLargest()
	if ctxSize > 0 {
		a.truncateLargest(ctx, ctxSize*overflowPct/100)
	}
	notice(ev, "the request was too long for the model's context window; trimmed old tool output, retrying")
	a.reportUsage(ev)
}

// truncateLargest repeatedly halves the largest message Content (never the
// system prompt at index 0) until the conversation fits budget tokens or no
// message is large enough to be worth cutting. It returns whether it changed
// anything.
func (a *Agent) truncateLargest(ctx context.Context, budget int) bool {
	changed := false
	for a.accurateTokens(ctx) > budget && a.halveLargest() {
		changed = true
	}
	return changed
}

// halveLargest cuts the largest message content in half, or drops the largest reasoning, and
// reports whether one was large enough to be worth cutting. The system prompt is never cut, and the
// goal (the first user message: a ticket run's ticket) only when nothing else is left to cut.
func (a *Agent) halveLargest() bool {
	const marker = "\n... [truncated to fit context]"
	goal := firstUserIndex(a.messages)
	idx, size, reasoning := -1, 0, false
	for i := 1; i < len(a.messages); i++ {
		if n := len(a.messages[i].ReasoningContent); n > size {
			idx, size, reasoning = i, n, true
		}
		if n := len(a.messages[i].Content); n > size && i != goal {
			idx, size, reasoning = i, n, false
		}
	}
	if reasoning && size >= 256 {
		a.messages[idx].ReasoningContent = ""
		return true
	}
	if size < 256 && goal > 0 {
		idx, size = goal, len(a.messages[goal].Content)
	}
	if idx < 0 || size < 256 {
		return false
	}
	a.messages[idx].Content = strings.ToValidUTF8(a.messages[idx].Content[:size/2], "") + marker
	return true
}

// Compact is the manual entry point for the /compact command: it always
// summarizes the closed prefix, optionally honoring user instructions, and
// returns a short status line. Auto-compaction uses compactNow directly.
func (a *Agent) Compact(ctx context.Context, instructions string, ev Events) (string, error) {
	return a.compactNow(ctx, instructions, "manual", ev)
}

// compactNow performs stage 3: back up the history, fire PreCompact, summarize
// the prefix between the goal and the verbatim tail, and splice the summary in
// after the goal. It preserves system[0] and the original goal verbatim.
func (a *Agent) compactNow(ctx context.Context, instructions, trigger string, ev Events) (string, error) {
	a.mu.Lock()
	cfg := a.compact
	sessionID := a.sessionID
	a.compactSeq++
	seq := a.compactSeq
	a.mu.Unlock()

	keepTurns := cfg.KeepTurns
	if keepTurns < 1 {
		keepTurns = DefaultCompactConfig().KeepTurns
	}
	goal := firstUserIndex(a.messages)
	if goal < 0 {
		return "nothing to compact", nil
	}
	boundary := safeBoundary(a.messages, keepTurns)
	if boundary <= goal+1 {
		return "nothing to compact yet", nil
	}
	toSummarize := a.messages[goal+1 : boundary]

	if err := backupMessages(sessionID, seq, a.Messages()); err != nil {
		notice(ev, "could not back up history before compaction: "+err.Error())
	}
	a.fireHooks(ctx, hooks.EventPreCompact, hooks.Input{ToolName: trigger, Source: trigger}, ev)

	if trigger == "auto" {
		notice(ev, fmt.Sprintf("context is within %d tokens of the window, auto-compacting...",
			cfg.CtxSize-summaryAt(cfg.CtxSize)))
	} else {
		notice(ev, "compacting context...")
	}
	// The summary reads the old tool output as an eviction leaves it: with none evicted before (a
	// self-hosted server), all of it would leave the summary itself too little room.
	read, _ := evictToolResults(toSummarize, cfg.KeepTools, len(toSummarize))
	rejected := 0
	reject := func(body string, err error) {
		rejected++
		name := fmt.Sprintf("%d.rejected-%d", seq, rejected)
		if err := writeBackup(sessionID, name, map[string]string{"error": err.Error(), "summary": body}); err != nil {
			notice(ev, "could not save the rejected summary: "+err.Error())
		}
	}
	summary, err := summarize(ctx, a.client, a.temp, read, instructions, reject, ev)
	if err != nil {
		return "", err
	}

	before := estimateAll(a.messages)
	newMsgs := make([]llm.Message, 0, 2+1+len(a.messages)-boundary)
	newMsgs = append(newMsgs, a.messages[0], a.messages[goal])
	newMsgs = append(newMsgs, summary)
	newMsgs = append(newMsgs, a.messages[boundary:]...)
	a.messages = newMsgs

	a.reportUsage(ev)
	dropped := before - estimateAll(a.messages)
	if dropped < 0 {
		dropped = 0
	}
	status := fmt.Sprintf("compacted context: summarized %d messages, freed ~%d tokens",
		len(toSummarize), dropped)
	notice(ev, status)
	return status, nil
}
