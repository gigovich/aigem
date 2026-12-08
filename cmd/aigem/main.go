package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/gigovich/aigem/internal/agent"
	"github.com/gigovich/aigem/internal/auth"
	"github.com/gigovich/aigem/internal/config"
	"github.com/gigovich/aigem/internal/hooks"
	"github.com/gigovich/aigem/internal/llm"
	"github.com/gigovich/aigem/internal/local"
	"github.com/gigovich/aigem/internal/runner"
	"github.com/gigovich/aigem/internal/search"
	"github.com/gigovich/aigem/internal/skill"
	"github.com/gigovich/aigem/internal/tools"
	"github.com/gigovich/aigem/internal/trace"
	"github.com/gigovich/aigem/internal/tui"
)

// version labels this client to MCP servers in the initialize handshake and is
// what `aigem version` prints. Release builds stamp it with -ldflags; a plain
// `go build` leaves the placeholder, and a `go install` of a tagged module
// picks the tag up from the build info below.
var version = "dev"

// commit and date are stamped by the release build; they stay empty otherwise.
var (
	commit = ""
	date   = ""
)

// versionString renders the full version line. When the binary was not stamped
// (a bare `go install`), it falls back to the module version the toolchain
// recorded in the build info, so installed builds still identify themselves.
func versionString() string {
	v := version
	if v == "dev" {
		if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			v = bi.Main.Version
		}
	}
	if commit != "" {
		v += " (" + commit
		if date != "" {
			v += ", " + date
		}
		v += ")"
	}
	return v
}

const topLevelUsage = `usage:
  aigem [flags]              open the TUI in the current directory
  aigem -p '<prompt>'        run one prompt non-interactively and exit

  aigem auth ...             manage provider credentials
  aigem models ...           list models; set up and control the local server
  aigem usage ...            report token usage and remaining quota
  aigem search ...           configure the web-search backend
  aigem mcp ...              manage MCP servers
  aigem paths ...            manage approved paths outside the working directory
  aigem web                  serve the browser UI on a loopback port
  aigem version              print the version

flags:`

// Built-in local-provider defaults, shared by the flag defaults and the
// auth/models subcommands so the two never drift.
const (
	defaultURL       = "http://127.0.0.1:9280"
	defaultCtxSize   = 262144
	defaultMaxTokens = 8192
)

// localProvider builds the registry's local provider from the local config, or
// none when the local model was never set up.
func localProvider(cfg local.Config, setUp bool, maxTokens int) llm.Provider {
	if !setUp {
		return llm.Provider{}
	}
	return llm.LocalProvider(cfg.BaseURL(), cfg.ModelName, cfg.CtxSize, maxTokens)
}

// flagWasSet reports whether the named flag was passed explicitly (vs. its
// default), so config values only yield to flags the user actually set.
func flagWasSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

// hostPortFromURL extracts host and port from a base URL like
// http://127.0.0.1:9280, falling back to the given defaults on parse failure.
func hostPortFromURL(raw, defHost string, defPort int) (string, int) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return defHost, defPort
	}
	host := u.Hostname()
	port := defPort
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err == nil {
			port = n
		}
	}
	if host == "" {
		host = defHost
	}
	return host, port
}

// ensureLocalReady handles the local model when it is the resolved startup
// selection. Only -p (non-interactive) mode acts here: it auto-starts an
// initialized-but-down server and fatals when the model was never set up, since
// it cannot prompt. Interactive front-ends do nothing at startup - the user
// picks a model first and only then sets up / starts the local one on demand
// (the TUI /model flow), so startup never blocks on local setup.
func ensureLocalReady(cfg local.Config, nonInteractive bool) {
	if !nonInteractive {
		return
	}
	switch local.Assess(cfg, local.Exists()) {
	case local.ActionNeedsStart:
		if err := startLocalServerCLI(cfg); err != nil {
			fatal(err)
		}
	case local.ActionNeedsInit:
		fatal(fmt.Errorf("local model not initialized; run `aigem models init` first"))
	}
}

func main() {
	// "aigem mcp ..." and "aigem auth ..." manage config and exit before the flag
	// parser (which is tuned for the chat front-ends) ever runs.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "mcp":
			if err := runMCPCommand(os.Args[2:]); err != nil {
				fatal(err)
			}
			return
		case "auth":
			if err := runAuthCommand(os.Args[2:]); err != nil {
				fatal(err)
			}
			return
		case "models":
			if err := runModelsCommand(os.Args[2:]); err != nil {
				fatal(err)
			}
			return
		case "usage":
			if err := runUsageCommand(os.Args[2:]); err != nil {
				fatal(err)
			}
			return
		case "search":
			if err := runSearchCommand(os.Args[2:]); err != nil {
				fatal(err)
			}
			return
		case "paths":
			if err := runPathsCommand(os.Args[2:]); err != nil {
				fatal(err)
			}
			return
		case "web":
			if err := runWebCommand(os.Args[2:]); err != nil {
				fatal(err)
			}
			return
		case "version", "--version", "-v":
			fmt.Println("aigem " + versionString())
			return
		case "help":
			fmt.Println(topLevelUsage)
			flag.CommandLine.SetOutput(os.Stdout)
			flag.PrintDefaults()
			return
		default:
			// A bare word that is not a subcommand is a typo, not a request to
			// open an interactive session in this directory. Flags still fall
			// through to the chat front-ends below.
			if !strings.HasPrefix(os.Args[1], "-") {
				fatal(fmt.Errorf("unknown command %q\n\n%s", os.Args[1], topLevelUsage))
			}
		}
	}

	url := flag.String("url", defaultURL, "llama.cpp server base URL")
	model := flag.String("model", "",
		"model to use: provider/id (e.g. openai/gpt-5.6-sol), a bare local model name, or empty for the default")
	cwd := flag.String("cwd", ".", "working directory (sandbox root)")
	temp := flag.Float64("temp", 0.3, "sampling temperature")
	maxTokens := flag.Int("max-tokens", defaultMaxTokens, "cap tokens per response (bounds runaway generation; 0 = no cap)")
	ctxSize := flag.Int("ctx-size", defaultCtxSize, "model context window in tokens (for the usage gauge)")
	repl := flag.Bool("repl", false, "run the plain CLI REPL instead of the TUI")
	prompt := flag.String("p", "", "run a single prompt non-interactively and exit")
	yes := flag.Bool("y", false, "auto-approve confirm-gated tools in -p mode (bash requires --capability-profile shell or dangerous-shell)")
	traceJSON := flag.String("trace-json", "",
		"record the run's tool and delegation activity as JSONL to this file (-p mode only)")
	capProfileName := flag.String("capability-profile", tools.DefaultCapabilityProfile,
		"non-interactive capability profile: read-only, workspace-write, shell, or dangerous-shell")
	trustProject := flag.Bool("trust-project-hooks", false,
		"trust and run this project's local hooks (.aigem/.claude settings)")
	trustProjectMCP := flag.Bool("trust-project-mcp", false,
		"trust and start this project's currently configured local MCP servers and approval policies")
	trustProjectSkills := flag.Bool("trust-project-skills", false,
		"trust this project's current local skill definitions")
	compactAuto := flag.Bool("compact-auto", true, "enable automatic context compaction")
	compactAtPct := flag.Int("compact-at-pct", config.CompactAtPct(),
		"context % at which to summarize (stage 3); compactAtPct in settings.json sets the default")
	defCompact := agent.DefaultCompactConfig()
	evictAtPct := flag.Int("evict-at-pct", defCompact.EvictAtPct,
		"context % at which to evict old tool output (stage 1+2)")
	keepTurns := flag.Int("compact-keep-turns", defCompact.KeepTurns,
		"recent user turns kept verbatim across summarization")
	keepTools := flag.Int("compact-keep-tools", defCompact.KeepTools,
		"recent tool results kept verbatim during eviction")
	turnTimeout := flag.Duration("turn-timeout", agent.DefaultBudgetMaxDuration, "wall-clock budget for one -p turn (0 disables)")
	maxModelRounds := flag.Int("max-model-rounds", agent.DefaultBudgetMaxModelRounds, "max model rounds for one -p turn (0 disables)")
	maxToolCalls := flag.Int("max-tool-calls", agent.DefaultBudgetMaxToolCalls, "max tool calls for one -p turn (0 disables)")
	maxRepeatToolCalls := flag.Int("max-repeat-tool-calls", agent.DefaultBudgetMaxRepeatedToolCalls, "max identical tool calls for one -p turn (0 disables)")
	flag.Parse()

	// Refused rather than ignored: an interactive front-end would print a warning
	// and then paint over it, so the flag would look like it worked. Checked here,
	// before startup opens a model, dials MCP servers, and runs SessionStart.
	if *traceJSON != "" && *prompt == "" {
		fatal(errors.New("--trace-json records a -p run; it has no effect on the TUI or --repl"))
	}
	// Resolved here for the same reason, even though only -p uses it: a name that
	// does not exist is a run that was always going to fail, and refusing it
	// later means refusing it after the SessionStart hook has run the person's
	// own commands and every MCP server has been started.
	capProfile, capProfileErr := tools.ResolveCapabilityProfile(*capProfileName)
	if capProfileErr != nil && *prompt != "" {
		fatal(capProfileErr)
	}

	// Resolve the model from the registry. A bare --model name configures the
	// local provider (back-compat); a provider/id ref selects another provider;
	// empty prefers an authenticated OpenAI, else local.
	localCfg, localSetUp, _ := local.Load()
	localSetUp = localSetUp || flagWasSet("url")
	if flagWasSet("url") {
		localCfg.Host, localCfg.Port = hostPortFromURL(*url, localCfg.Host, localCfg.Port)
	}
	if flagWasSet("ctx-size") {
		localCfg.CtxSize = *ctxSize
	}
	selectionRef := *model
	if *model != "" && !strings.Contains(*model, "/") {
		localCfg.ModelName = *model
		localSetUp = true
		selectionRef = llm.LocalProviderID + "/" + *model
	}
	modelReg, modelWarns := llm.NewRegistry(*cwd, localProvider(localCfg, localSetUp, *maxTokens))
	for _, w := range modelWarns {
		fmt.Fprintln(os.Stderr, "warning: models config:", w)
	}
	if selectionRef == "" {
		selectionRef = preferredModelRef(modelReg)
	}
	// If the resolved selection is the local model, in -p mode make sure it is
	// set up and serving before we try to open it (interactive front-ends defer
	// this to an explicit model selection).
	if prov, _, rerr := modelReg.Resolve(selectionRef); rerr == nil && prov.ID == llm.LocalProviderID {
		ensureLocalReady(localCfg, *prompt != "")
	}
	// The TUI starts without a model it cannot open, and offers to add one or
	// sign in; -p and --repl have no way to do either.
	var backend llm.Backend = llm.NoModel{}
	var info llm.ModelInfo
	var openErr error
	interactive := *prompt == "" && !*repl
	if selectionRef == "" && !interactive {
		fatal(errors.New("no model added yet: run aigem and add one with /model add, or pass --model"))
	}
	if selectionRef != "" {
		b, _, i, err := auth.OpenModel(modelReg, selectionRef, *maxTokens)
		switch {
		case err == nil:
			backend, info = b, i
		case !interactive || *model != "":
			fatal(err)
		default:
			_, info, _ = modelReg.Resolve(selectionRef)
			openErr = err
		}
	}
	ref := llm.NewRef(backend)
	modelLabel, urlLabel := info.Ref(), backend.Endpoint()
	if info.ContextWindow > 0 {
		*ctxSize = info.ContextWindow
	}

	compactCfg := agent.CompactConfig{
		Auto:         *compactAuto,
		CtxSize:      *ctxSize,
		CompactAtPct: *compactAtPct,
		EvictAtPct:   *evictAtPct,
		KeepTurns:    *keepTurns,
		KeepTools:    *keepTools,
	}

	// First-run search setup: in an interactive front-end (TUI or REPL, never -p),
	// ask the user to pick a search provider before the session starts. Skipping it
	// just leaves the agent without web_search.
	if *prompt == "" && !search.Exists() {
		if err := runSearchSetup(); err != nil {
			fmt.Fprintln(os.Stderr, "warning: search setup skipped:", err)
		}
	}
	// Load the (possibly just-configured) search provider and expose web_search.
	searchCfg, err := search.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "warning: could not load search config:", err)
	}
	// The TUI asks about a withheld capability with an overlay, so printing the
	// same thing would be asking twice; -p and --repl have nobody to ask and
	// would otherwise lose a skill or a hook in silence.
	canAsk := *prompt == "" && !*repl
	env, notices, err := runner.Load(context.Background(), runner.Options{
		Cwd:                *cwd,
		Version:            version,
		Search:             searchCfg,
		TrustProjectHooks:  *trustProject,
		TrustProjectMCP:    *trustProjectMCP,
		TrustProjectSkills: *trustProjectSkills,
		// Printed as they are raised, not at the end: Load dials the MCP servers
		// and runs the SessionStart hook, and a terminal that reports nothing
		// until those finish reads as a hang.
		Notify: func(n runner.Notice) {
			if n.Askable && canAsk {
				return
			}
			fmt.Fprintln(os.Stderr, "warning:", n.Text)
		},
	})
	if err != nil {
		fatal(err)
	}
	defer env.Close() // also tears down stdio servers if a run path panics
	// skillNotices are repeated inside the TUI, which runs on the alt screen and
	// so never shows what was written to stderr before it started.
	var skillNotices []string
	for _, n := range notices {
		if n.InChat {
			skillNotices = append(skillNotices, n.Text)
		}
	}
	if env.SystemMessage != "" {
		fmt.Fprintln(os.Stderr, env.SystemMessage)
	}

	reg, err := env.NewTools()
	if err != nil {
		fatal(err)
	}
	// Directories the user has already approved for this project are read
	// without asking again. Each front-end installs its own approver for the
	// ones that are not yet granted; -p has no one to ask and keeps refusing.
	reg.SetPathGrants(true)

	// /new re-runs it so edits to AGENTS.md/CLAUDE.md/context.md take effect
	// without a restart. The instruction files it injected are marked in this
	// session's registry, so read_file returns a note instead of re-emitting
	// what is already in the prompt.
	buildSystem := func() string {
		sp, injected := env.SystemPrompt()
		reg.MarkInContext(injected)
		return sp
	}
	sysPrompt := buildSystem()

	if *prompt != "" {
		reg = reg.Subset(capProfile.Allow)
		turnBudget := agent.TurnBudget{
			MaxModelRounds:       *maxModelRounds,
			MaxToolCalls:         *maxToolCalls,
			MaxRepeatedToolCalls: *maxRepeatToolCalls,
			MaxDuration:          *turnTimeout,
		}
		runPrint(printRun{
			client: ref, reg: reg, temp: *temp, prompt: *prompt, autoApprove: *yes,
			capProfile: capProfile, turnBudget: turnBudget, sysPrompt: sysPrompt,
			agents: env.Agents, project: env.Project, skills: env.Skills, hooks: env.Hooks,
			compactCfg: compactCfg, tracePath: *traceJSON,
		})
		return
	}
	if *repl {
		runREPL(ref, reg, *temp, sysPrompt, env.Agents, env.Project, env.Skills, env.Hooks, compactCfg)
		return
	}
	m := tui.New(ref, reg, *temp, modelLabel, urlLabel, sysPrompt, *ctxSize, *maxTokens,
		env.Agents, env.Project, env.Skills, env.Hooks, env.MCP, env.SessionTitle, compactCfg, modelReg)
	m.SetSystemRebuilder(buildSystem)
	if openErr != nil {
		skillNotices = append(skillNotices, openErr.Error())
	}
	m.SetStartupNotices(skillNotices)
	m.SetPendingSkills(*cwd, env.Pending)
	if err := tui.Run(m); err != nil {
		env.Close() // defer is skipped by fatal's os.Exit; close before exiting
		fatal(err)
	}
}

// replPathApprover asks on the terminal about a path outside the working
// directory. "a" grants the file's directory for this project and is persisted;
// it is not offered for a write, which is approved one call at a time.
func replPathApprover(root string) tools.PathApprover {
	in := bufio.NewReader(os.Stdin)
	return func(path string, intent tools.PathIntent) tools.PathDecision {
		verb, choices := "read", "[y]es once / [a]lways this folder / [N]o"
		if intent.Write {
			verb, choices = "modify", "[y]es once / [N]o"
		}
		fmt.Printf("\n  [confirm] %s wants to %s %s\n  outside %s\n  %s ", intent.Tool, verb, path, root, choices)
		line, _ := in.ReadString('\n')
		switch strings.TrimSpace(strings.ToLower(line)) {
		case "y", "yes":
			return tools.PathAllowOnce
		case "a", "always":
			if intent.Write {
				return tools.PathDeny
			}
			return tools.PathAllowDir
		}
		return tools.PathDeny
	}
}

// llmStreamer is what the agent and its tools need from a backend. The retry
// decorator satisfies it, so it can stand in for the *llm.Ref everywhere the
// model is called, while the Ref keeps serving model metadata and usage.
type llmStreamer interface {
	Stream(ctx context.Context, messages []llm.Message, tools []llm.Tool, temperature float64,
		onEvent func(llm.StreamEvent)) (llm.Message, error)
}

// retrying wraps the live backend so a transient provider failure (429/5xx, an
// overloaded backend, a dropped stream) is retried instead of ending the run. It
// wraps the Ref, not the backend inside it, so a model switch keeps the retries.
// notice reports each backoff so the wait does not read as a hang.
func retrying(client *llm.Ref, notice func(string)) llmStreamer {
	r := llm.NewRetrying(client, runner.RetryAttempts)
	r.SetOnRetry(func(n llm.RetryNotice) {
		reason := ""
		if n.Err != nil {
			reason = ": " + firstLine(n.Err.Error())
		}
		notice(fmt.Sprintf("provider call failed, retrying in %s (attempt %d of %d)%s",
			n.Delay.Round(time.Second), n.Attempt+1, n.Attempts, reason))
	})
	return r
}

// registerSkillTool adds the skill tool to reg when there are model-invocable
// skills (NewSkillTool returns nil otherwise).
func registerSkillTool(reg *tools.Registry, skills *skill.Registry, client llmStreamer, temp float64,
	confirm agent.ConfirmFunc) {
	if st := agent.NewSkillTool(skills, client, reg, temp, confirm); st != nil {
		reg.Register(st)
	}
}

func runREPL(client *llm.Ref, reg *tools.Registry, temp float64, sysPrompt string,
	agents *agent.SubagentRegistry, project string, skills *skill.Registry, runner *hooks.Runner,
	compactCfg agent.CompactConfig) {
	confirm := func(name string, args json.RawMessage) bool {
		fmt.Printf("\n  [confirm] run %s %s ? [y/N] ", name, string(args))
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		return strings.TrimSpace(strings.ToLower(line)) == "y"
	}
	reg.SetPathApprover(replPathApprover(reg.Root()))
	stream := retrying(client, func(text string) { fmt.Printf("\n  ⚠ %s\n", text) })
	reg.Register(agent.NewTaskTool(stream, reg, temp, confirm, agents, project))
	registerSkillTool(reg, skills, stream, temp, confirm)
	ag := agent.New(stream, reg, temp, confirm, sysPrompt)
	reg.Register(agent.NewTodoTool(ag))
	ag.SetHooks(runner)
	ag.SetCompaction(compactCfg)
	ag.WatchSkills(skills.Conditional())

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	fmt.Println("aigem REPL - type a message, Ctrl+C to quit.")
	for {
		fmt.Print("\n> ")
		if !in.Scan() {
			return
		}
		input := strings.TrimSpace(in.Text())
		if input == "" {
			continue
		}
		ev := agent.Events{
			OnContent: func(d string) { fmt.Print(d) },
			OnToolStart: func(_, name string, args json.RawMessage) {
				fmt.Printf("\n  · %s %s\n", name, string(args))
			},
			OnToolEnd: func(_, _, result string, _ error) {
				fmt.Printf("  ⤷ %s\n", firstLine(result))
			},
			OnNotice: func(text string) { fmt.Printf("\n  ⚠ %s\n", text) },
		}
		if _, err := ag.Run(context.Background(), input, ev); err != nil {
			fmt.Printf("\n[error] %v\n", err)
		}
		fmt.Println()
	}
}

// printRun is everything one non-interactive run needs. It is a struct because
// the positional form had grown past a dozen arguments, where the compiler stops
// catching a swapped pair.
type printRun struct {
	client      *llm.Ref
	reg         *tools.Registry
	temp        float64
	prompt      string
	autoApprove bool
	capProfile  tools.CapabilityProfile
	turnBudget  agent.TurnBudget
	sysPrompt   string
	agents      *agent.SubagentRegistry
	project     string
	skills      *skill.Registry
	hooks       *hooks.Runner
	compactCfg  agent.CompactConfig
	tracePath   string
}

// runPrint executes one prompt non-interactively. Tool activity is written to
// stderr so stdout carries only the model's final answer.
func runPrint(o printRun) {
	client, reg, temp, capProfile := o.client, o.reg, o.temp, o.capProfile
	confirm := func(name string, args json.RawMessage) bool {
		if !o.autoApprove {
			fmt.Fprintf(os.Stderr, "  [denied] %s %s (pass -y to allow within --capability-profile %s)\n", name, string(args), capProfile.Name)
			return false
		}
		// The bare name, not the "<agent> › bash" a subagent is announced under:
		// matching the decorated form would skip both gates below for exactly the
		// calls the profile is meant to constrain.
		if tools.BaseToolName(name) == "bash" {
			if !capProfile.AutoApproveBash {
				fmt.Fprintf(os.Stderr, "  [denied] %s %s (-y does not approve bash under --capability-profile %s; use shell or dangerous-shell)\n", name, string(args), capProfile.Name)
				return false
			}
			if tools.IsDestructive(name, args) && !capProfile.AutoApproveDestructiveBash {
				fmt.Fprintf(os.Stderr, "  [denied] %s %s (destructive bash requires --capability-profile dangerous-shell)\n", name, string(args))
				return false
			}
		}
		return true
	}
	stream := retrying(client, func(text string) { fmt.Fprintf(os.Stderr, "  ⚠ %s\n", text) })
	reg.Register(agent.NewTaskTool(stream, reg, temp, confirm, o.agents, o.project))
	registerSkillTool(reg, o.skills, stream, temp, confirm)
	ag := agent.New(stream, reg, temp, confirm, o.sysPrompt)
	reg.Register(agent.NewTodoTool(ag))
	ag.SetHooks(o.hooks)
	ag.SetTurnBudget(o.turnBudget)
	ag.SetCompaction(o.compactCfg)
	ag.WatchSkills(o.skills.Conditional())

	ev := agent.Events{
		OnContent: func(d string) { fmt.Print(d) },
		OnToolStart: func(_, name string, args json.RawMessage) {
			fmt.Fprintf(os.Stderr, "  · %s %s\n", name, string(args))
		},
		OnToolEnd: func(_, _, result string, _ error) {
			fmt.Fprintf(os.Stderr, "  ⤷ %s\n", firstLine(result))
		},
		OnNotice: func(text string) { fmt.Fprintf(os.Stderr, "  ⚠ %s\n", text) },
		OnAgentStart: func(id, ag, prompt string) {
			fmt.Fprintf(os.Stderr, "  ▸ %s: %s\n", ag, firstLine(prompt))
		},
		OnAgentEnd: func(id, result string, err error) {
			if err != nil {
				fmt.Fprintf(os.Stderr, "  ▸ failed: %v\n", err)
			}
		},
		OnSubToolStart: func(_, ag, _, name string, args json.RawMessage) {
			fmt.Fprintf(os.Stderr, "    ▸ %s:%s %s\n", ag, name, string(args))
		},
		OnSubToolEnd: func(_, _, _, _, result string, err error) {
			if err != nil {
				fmt.Fprintf(os.Stderr, "    ⤷ error: %v\n", err)
				return
			}
			fmt.Fprintf(os.Stderr, "    ⤷ %s\n", firstLine(result))
		},
		OnSubNotice: func(id, ag, text string) { fmt.Fprintf(os.Stderr, "    ⚠ %s: %s\n", ag, text) },
	}

	var rec *trace.Recorder
	if o.tracePath != "" {
		r, err := trace.Create(o.tracePath)
		if err != nil {
			fatal(fmt.Errorf("--trace-json %s: %w", o.tracePath, err))
		}
		rec = r
		rec.Start(o.prompt, client.Model().ID)
		ev = rec.Wrap(ev)
	}

	answer, err := ag.Run(context.Background(), o.prompt, ev)
	rec.End(answer, err)
	// Closed before fatal exits, or the trace of a failed run is lost - which is
	// the run most worth having. A trace that could not be written is fatal in
	// its own right: a truncated one reads as a run that simply did less.
	cerr := rec.Close()
	if err != nil {
		fatal(err)
	}
	if cerr != nil {
		fatal(fmt.Errorf("--trace-json %s: %w", o.tracePath, cerr))
	}
	o.hooks.Run(context.Background(), hooks.EventSessionEnd, hooks.Input{Source: "exit"})
	fmt.Println()
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " ..."
	}
	return s
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

// preferredModelRef is the model to run when none was named: the last one the
// user selected, if the user added it and it is usable, else the default.
// Empty when no model is added.
func preferredModelRef(reg *llm.Registry) string {
	if ref := savedModelRef(reg, config.LoadPrefs().Model); ref != "" {
		return ref
	}
	if def, ok := reg.DefaultPreferring(auth.IsAuthenticated); ok {
		return def.Ref()
	}
	return ""
}

// roleModelRef is the model saved for role when it is usable, else empty so the
// caller falls back to the default.
func roleModelRef(reg *llm.Registry, role string) string {
	return savedModelRef(reg, config.LoadPrefs().Roles[role])
}

// savedModelRef is a saved ref when the user added that model and it is usable
// now, else empty.
func savedModelRef(reg *llm.Registry, ref string) string {
	provider, id, _ := strings.Cut(ref, "/")
	if ref == "" || !reg.Trusted(provider, id) || !modelUsable(reg, ref) {
		return ""
	}
	return ref
}

// modelUsable reports whether ref resolves in the registry and can be opened now
// - a model whose provider needs auth but is not authenticated is not usable, so
// a stale saved preference never blocks startup.
func modelUsable(reg *llm.Registry, ref string) bool {
	p, _, err := reg.Resolve(ref)
	if err != nil {
		return false
	}
	return !p.NeedsAuth() || auth.IsAuthenticated(p.ID)
}
