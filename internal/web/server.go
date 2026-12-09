// Package web serves the browser UI and the API behind it.
//
// The daemon binds loopback unless it is told the public origin it will be
// reached under. That is what an origin check can be made of, and nothing in a
// request can supply it - X-Forwarded-Host is written by whoever is talking to
// us - so the operator states it with --origin, or the bind is refused. Putting
// `tailscale serve` or another reverse proxy in front of a loopback daemon
// stays the shape that needs no flag at all.
package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gigovich/aigem/internal/store"
)

// defaultAddr is where the daemon binds when the operator names no address: a
// loopback port the kernel picks, which is the shape that needs no --origin.
const defaultAddr = "127.0.0.1:0"

// Config configures the daemon.
type Config struct {
	// Addr is the listen address. It defaults to a loopback port chosen by the
	// kernel, and a non-loopback address is refused unless Origins says which
	// name the daemon answers to.
	Addr string
	// Origins are the public origins this daemon is reached at, scheme and all
	// ("https://aigem.example.ts.net"). Behind a reverse proxy the bind address
	// is not the name requests arrive under, so the operator states it here.
	Origins []string
	// Token authenticates every request except the page itself and /healthz.
	// One is generated when empty.
	Token string
	// CookieFile is where the browser sessions are kept across restarts. Empty
	// keeps them in memory, so a restart signs every browser out.
	CookieFile string
	// Assets serves the built UI. A daemon without one still serves /healthz and
	// answers every page with a 501 that says which build step is missing.
	Assets http.Handler
	// Backend is what the API is served out of. Everything under /api that is
	// not the sign-in exchange goes to it. It is required: see ErrNoBackend.
	Backend Backend
	// OIDC, when set, replaces the token and the cookie with a verified Bearer ID token.
	OIDC *OIDCConfig
	// SignOutURL is where a page sends the browser to sign out in OIDC mode; /api/meta carries it.
	SignOutURL string
}

// Server is a running daemon.
type Server struct {
	token    string
	allowed  allowlist
	assets   http.Handler
	hasUI    bool
	backend  Backend
	features map[string]bool
	ln       net.Listener
	// mux owns every route. It is a field rather than a local in New so that the
	// route files added as the API grows register on the server they belong to,
	// instead of each one being handed a mux by a constructor that has to know
	// about all of them.
	mux  *http.ServeMux
	http *http.Server

	oidc     *oidcGate
	signOut  string
	failures *limiter
	sockets  sockets
	// hub carries state deltas to the connected pages and owns the daemon's
	// revision counter; conns is every websocket net/http has handed over, so
	// that Close can reach connections the http.Server no longer knows about.
	hub   *hub
	conns hijacked

	mu           sync.Mutex
	backendClose sync.Once
	// cookies are the live browser sessions and when each expires. They are
	// written to cookieStore on every change when there is one, and held in
	// memory alone when there is not.
	cookies     map[string]time.Time
	cookieStore *store.File[cookieFile]
	closed      bool
}

// New binds the listener and builds the routes. The daemon is not serving until
// Serve is called, but Addr, Token and URL are usable as soon as this returns,
// so the caller can print the link before the first request arrives.
func New(cfg Config) (*Server, error) {
	// Before anything with a cost: a nil backend is a wiring mistake, and every
	// later step here either binds a port or generates a credential.
	if cfg.Backend == nil {
		return nil, ErrNoBackend
	}
	addr := cfg.Addr
	if addr == "" {
		addr = defaultAddr
	}
	token := cfg.Token
	if token == "" {
		t, err := newToken()
		if err != nil {
			return nil, fmt.Errorf("web: could not generate a token: %w", err)
		}
		token = t
	}
	// Before the listener, so a refusal to serve does not leave a port bound.
	if err := CheckBind(addr, cfg.Origins); err != nil {
		return nil, err
	}
	var gate *oidcGate
	if cfg.OIDC != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		g, err := newOIDC(ctx, *cfg.OIDC)
		cancel()
		if err != nil {
			return nil, err
		}
		gate = g
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("web: listen on %s: %w", addr, err)
	}
	// checkBind reads the address as written; this reads what the kernel
	// actually gave us. "localhost" goes through the system resolver, and a host
	// whose resolver answers with a routable address would otherwise pass the
	// string test and bind where the network can reach.
	if err := checkBound(ln.Addr(), cfg.Origins); err != nil {
		_ = ln.Close()
		return nil, err
	}
	allowed, err := hostsFor(ln.Addr(), cfg.Origins)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}

	cookies := cookieStoreFor(cfg.CookieFile)
	s := &Server{
		token:   token,
		allowed: allowed,
		assets:  cfg.Assets,
		// Read before the fallback below replaces a nil handler, so it reports
		// whether this daemon was given a UI rather than whether it has
		// something to answer with - which is always.
		hasUI:       cfg.Assets != nil,
		backend:     cfg.Backend,
		oidc:        gate,
		signOut:     cfg.SignOutURL,
		features:    featuresFor(cfg.Backend),
		failures:    newLimiter(),
		cookies:     loadCookies(cookies),
		cookieStore: cookies,
		mux:         http.NewServeMux(),
		hub:         newHub(),
		conns:       hijacked{conns: make(map[*wsConn]struct{})},
	}
	if s.assets == nil {
		s.assets = noAssets()
	}
	s.routes()

	s.ln = ln
	s.http = &http.Server{
		// One wrapper rather than a call per handler: the page and the bundle are
		// the responses the policy exists for, and they are served by
		// http.FileServerFS, which will never call anything of ours. Every route
		// added later is covered by construction - as far as the connection is
		// ours. A websocket handshake the upgrade itself refuses is answered on
		// a hijacked connection by a library that writes the whole response, so
		// a route that upgrades checks what it can before handing over: see
		// handleControlSocket.
		Handler: withSecurityHeaders(s.mux),
		// net/http answers "OPTIONS *" itself, without ever calling Handler, so
		// that one response would leave without the policy.
		DisableGeneralOptionsHandler: true,
		// A websocket hijacks the connection before any of these apply, so they
		// bound the plain HTTP surface only. ReadHeaderTimeout is the one that
		// matters here: without it a connection that opens and says nothing
		// holds a slot indefinitely.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	return s, nil
}

// routes registers everything this daemon answers. The catch-all is last and
// serves the page, so any path not named here is a screen the UI routes in the
// browser - except under /api/, which the assets handler 404s rather than
// answering a JSON client with HTML.
//
// Nothing here applies the security headers: they wrap the whole mux in New, so
// a route added without thinking about them is still covered.
func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	// The catch-all below matches every method, so the mux never reports a method
	// mismatch on its own. A more specific pattern has to say so.
	s.mux.HandleFunc("/healthz", methodNotAllowed("GET, HEAD"))
	// The exchange is guarded like every other route, so it accepts either
	// credential: a page with a cookie about to lapse renews it the same way it
	// got one, and a page with only the URL token gets its first.
	s.api("POST /api/auth/session", s.handleAuthSession)
	s.api("DELETE /api/auth/session", s.handleAuthLogout)
	s.mux.HandleFunc("/api/auth/session", methodNotAllowed("POST, DELETE"))
	s.mux.HandleFunc("GET /api/auth/sign-out", s.handleSignOut)
	s.mux.HandleFunc("/api/auth/sign-out", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/meta", s.handleMeta)
	s.mux.HandleFunc("/api/meta", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/socket", s.handleControlSocket)
	s.mux.HandleFunc("/api/socket", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/runs", s.handleRuns)
	s.api("POST /api/runs", s.handleOpenRun)
	s.mux.HandleFunc("/api/runs", methodNotAllowed("GET, HEAD, POST"))
	s.api("GET /api/runs/{id}", s.handleRun)
	s.api("DELETE /api/runs/{id}", s.handleRemoveRun)
	s.mux.HandleFunc("/api/runs/{id}", methodNotAllowed("GET, HEAD, DELETE"))
	s.api("GET /api/runs/{id}/events", s.handleRunEvents)
	s.mux.HandleFunc("/api/runs/{id}/events", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/runs/{id}/socket", s.handleRunSocket)
	s.mux.HandleFunc("/api/runs/{id}/socket", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/runs/{id}/blobs/{seq}", s.handleRunBlob)
	s.mux.HandleFunc("/api/runs/{id}/blobs/{seq}", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/runs/{id}/artifacts", s.handleRunArtifacts)
	s.mux.HandleFunc("/api/runs/{id}/artifacts", methodNotAllowed("GET, HEAD"))
	s.api("POST /api/runs/{id}/stop", s.handleStopRun)
	s.mux.HandleFunc("/api/runs/{id}/stop", methodNotAllowed("POST"))
	s.api("POST /api/runs/{id}/pause", s.handlePauseRun)
	s.mux.HandleFunc("/api/runs/{id}/pause", methodNotAllowed("POST"))
	s.api("POST /api/runs/{id}/resume", s.handleResumeRun)
	s.mux.HandleFunc("/api/runs/{id}/resume", methodNotAllowed("POST"))
	s.api("GET /api/models", s.handleModels)
	s.api("POST /api/models", s.handleAddModels)
	s.api("DELETE /api/models", s.handleRemoveModel)
	s.mux.HandleFunc("/api/models", methodNotAllowed("GET, HEAD, POST, DELETE"))
	s.api("GET /api/providers", s.handleProviders)
	s.mux.HandleFunc("/api/providers", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/providers/models", s.handleProviderModels)
	s.mux.HandleFunc("/api/providers/models", methodNotAllowed("GET, HEAD"))
	s.api("POST /api/models/default", s.handleDefaultModel)
	s.mux.HandleFunc("/api/models/default", methodNotAllowed("POST"))
	s.api("POST /api/models/role", s.handleRoleModel)
	s.mux.HandleFunc("/api/models/role", methodNotAllowed("POST"))
	s.api("POST /api/auth/login", s.handleLoginBegin)
	s.mux.HandleFunc("/api/auth/login", methodNotAllowed("POST"))
	s.api("GET /api/auth/login/{id}", s.handleLogin)
	s.api("DELETE /api/auth/login/{id}", s.handleLoginCancel)
	s.mux.HandleFunc("/api/auth/login/{id}", methodNotAllowed("GET, HEAD, DELETE"))
	s.api("POST /api/auth/login/{id}/paste", s.handleLoginPaste)
	s.mux.HandleFunc("/api/auth/login/{id}/paste", methodNotAllowed("POST"))
	s.api("GET /api/skills", s.handleSkills)
	s.mux.HandleFunc("/api/skills", methodNotAllowed("GET, HEAD"))
	// One guarded dispatcher avoids ServeMux's intentional conflict between the
	// literal POST /trust and the variable GET /{name}; it keeps a method
	// fallback for both shapes rather than making either one a catch-all.
	s.api("/api/skills/{name}", s.handleSkillPath)
	s.api("GET /api/commands", s.handleCommands)
	s.mux.HandleFunc("/api/commands", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/usage", s.handleUsage)
	s.mux.HandleFunc("/api/usage", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/activity", s.handleActivity)
	s.mux.HandleFunc("/api/activity", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/fs", s.handleDirs)
	s.mux.HandleFunc("/api/fs", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/projects", s.handleProjects)
	s.api("POST /api/projects", s.handleAddProject)
	s.mux.HandleFunc("/api/projects", methodNotAllowed("GET, HEAD, POST"))
	s.api("PATCH /api/projects/{id}", s.handleUpdateProject)
	s.api("DELETE /api/projects/{id}", s.handleRemoveProject)
	s.mux.HandleFunc("/api/projects/{id}", methodNotAllowed("PATCH, DELETE"))
	s.api("GET /api/projects/{id}/repos", s.handleProjectRepos)
	s.mux.HandleFunc("/api/projects/{id}/repos", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/projects/{id}/trust", s.handleProjectTrust)
	s.mux.HandleFunc("/api/projects/{id}/trust", methodNotAllowed("GET, HEAD"))
	s.api("POST /api/projects/{id}/trust/hooks", s.handleApproveHooks)
	s.mux.HandleFunc("/api/projects/{id}/trust/hooks", methodNotAllowed("POST"))
	s.api("POST /api/projects/{id}/trust/mcp/{server}", s.handleApproveMCP)
	s.mux.HandleFunc("/api/projects/{id}/trust/mcp/{server}", methodNotAllowed("POST"))
	s.api("GET /api/projects/{id}/paths", s.handlePathGrants)
	s.api("DELETE /api/projects/{id}/paths", s.handleForgetPathGrants)
	s.mux.HandleFunc("/api/projects/{id}/paths", methodNotAllowed("GET, HEAD, DELETE"))
	s.api("GET /api/projects/{id}/tickets", s.handleTickets)
	s.api("POST /api/projects/{id}/tickets", s.handleCreateTicket)
	s.mux.HandleFunc("/api/projects/{id}/tickets", methodNotAllowed("GET, HEAD, POST"))
	s.api("GET /api/projects/{id}/tickets/{tid}", s.handleTicket)
	s.api("PATCH /api/projects/{id}/tickets/{tid}", s.handleUpdateTicket)
	s.api("DELETE /api/projects/{id}/tickets/{tid}", s.handleDeleteTicket)
	s.mux.HandleFunc("/api/projects/{id}/tickets/{tid}", methodNotAllowed("GET, HEAD, PATCH, DELETE"))
	s.api("POST /api/projects/{id}/tickets/{tid}/comments", s.handleCommentTicket)
	s.mux.HandleFunc("/api/projects/{id}/tickets/{tid}/comments", methodNotAllowed("POST"))
	s.api("POST /api/projects/{id}/tickets/{tid}/run", s.handleRunTicket)
	s.mux.HandleFunc("/api/projects/{id}/tickets/{tid}/run", methodNotAllowed("POST"))
	s.api("POST /api/projects/{id}/tickets/{tid}/merge", s.handleMergeTicket)
	s.mux.HandleFunc("/api/projects/{id}/tickets/{tid}/merge", methodNotAllowed("POST"))
	s.api("POST /api/projects/{id}/tickets/{tid}/plan", s.handlePlanTicket)
	s.mux.HandleFunc("/api/projects/{id}/tickets/{tid}/plan", methodNotAllowed("POST"))
	s.api("POST /api/projects/{id}/tickets/{tid}/approve", s.handleApproveTicket)
	s.mux.HandleFunc("/api/projects/{id}/tickets/{tid}/approve", methodNotAllowed("POST"))
	s.api("POST /api/projects/{id}/tickets/{tid}/reject", s.handleRejectTicket)
	s.mux.HandleFunc("/api/projects/{id}/tickets/{tid}/reject", methodNotAllowed("POST"))
	s.api("POST /api/projects/{id}/tickets/{tid}/revise", s.handleReviseTicket)
	s.mux.HandleFunc("/api/projects/{id}/tickets/{tid}/revise", methodNotAllowed("POST"))
	s.api("GET /api/projects/{id}/tickets/{tid}/attachments/{aid}", s.handleTicketAttachment)
	s.mux.HandleFunc("/api/projects/{id}/tickets/{tid}/attachments/{aid}", methodNotAllowed("GET, HEAD"))
	s.api("GET /api/projects/{id}/worktrees", s.handleWorktrees)
	s.mux.HandleFunc("/api/projects/{id}/worktrees", methodNotAllowed("GET, HEAD"))
	s.api("DELETE /api/projects/{id}/worktrees/{name}", s.handleDiscardWorktree)
	s.mux.HandleFunc("/api/projects/{id}/worktrees/{name}", methodNotAllowed("DELETE"))
	s.mux.Handle("/", s.assets)
}

// api registers a route that needs a credential. Registering an API handler
// through it rather than through s.mux is the discipline the package keeps, so
// that a route left open is a visible line in routes() rather than a missing
// wrapper somewhere in a file of handlers. It is a convention and not a lock:
// s.mux is still reachable, and the 405 fallback above is the one deliberate
// use of it under /api/.
func (s *Server) api(pattern string, h http.HandlerFunc) {
	s.mux.HandleFunc(pattern, s.Guard(h))
}

// Serve runs until Close. A closed server is not an error.
func (s *Server) Serve() error {
	err := s.http.Serve(s.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close stops the daemon. Calling it twice is safe.
//
// It blocks until the websockets it closed have given their socket-cap slots
// back, up to wsDrainTimeout, so that a caller which returns from here can say
// the daemon's connections are gone rather than that they were asked to go.
func (s *Server) Close() error {
	s.backendClose.Do(func() {
		if b, ok := s.backend.(BackendShutdown); ok {
			b.CloseBackend()
		}
	})
	s.mu.Lock()
	// The table goes with the process. The file is deliberately left alone:
	// stopping the daemon is not a revocation when it has one, which is the
	// whole point of it having one.
	s.closed = true
	s.cookies = map[string]time.Time{}
	s.mu.Unlock()

	// Before http.Close, which does not know about them: a hijacked connection
	// is no longer the http.Server's, so nothing else would ever end the
	// goroutines behind it or give back the socket-cap slot it holds.
	s.conns.closeAll()

	err := s.http.Close()
	// http.Server only knows about listeners Serve registered, so a Server that
	// was built and then abandoned - an error on a later step, a test that never
	// serves - would otherwise hold the port for the life of the process.
	if lerr := s.ln.Close(); lerr != nil && err == nil && !errors.Is(lerr, net.ErrClosed) {
		err = lerr
	}

	// The slot is released by Guard, after the handler it wrapped has returned,
	// so waiting for the count to reach zero is how every socket that was open
	// when Close started becomes a fact rather than something a test polls for.
	// A handshake that had passed Guard but not yet reached the registry is not
	// covered by that and does not need to be: the registry refuses it, and the
	// handler closes what it accepted and unwinds.
	if !s.sockets.drain(wsDrainTimeout) {
		slog.Warn("a websocket did not release its slot before the daemon stopped waiting",
			"after", wsDrainTimeout)
	}
	return err
}

// Publish tells the connected pages that something changed, and returns the
// revision it assigned.
//
// It is the backend's half of the control stream. The Backend interface is pull
// only - the router asks, the backend answers - and most of what changes about
// a run does not happen during a request: a conversation takes its name on the
// first message, which arrives up a websocket. Without this, a page other than
// the one that caused it is told nothing until some later mutation moves the
// revision.
//
// kind is the message type a client switches on, and data is the delta. Neither
// is interpreted here. It does not block: a page that has stopped reading is
// disconnected rather than waited for.
func (s *Server) Publish(kind string, data any) uint64 { return s.hub.publish(kind, data) }

// Addr is the bound address, with the port the kernel chose when none was given.
func (s *Server) Addr() net.Addr { return s.ln.Addr() }

// Token is the credential every request must carry.
func (s *Server) Token() string { return s.token }

// SignInURL is what a person opens: the address with the token already in it,
// in the style of jupyter, so there is no separate step of pasting a secret.
// The page trades it for a cookie on its first load and takes it back out of
// the address bar, so it is a secret in transit rather than one in browser
// history.
//
// The name is the warning. It returns a credential in a string, so a caller
// that prints it is publishing the token - which the terminal that started the
// daemon is entitled to, and a log file, a status output or an error message is
// not. Everything that is not signing a person in wants Base.
//
// A configured origin wins over the bind address. Behind a proxy the daemon is
// bound to a loopback port nobody outside the machine can reach, and printing
// that is printing a link that does not work.
func (s *Server) SignInURL() string {
	if s.oidc != nil {
		return s.Base()
	}
	return s.Base() + "?token=" + s.token
}

// Base is the daemon's address with no credential in it.
func (s *Server) Base() string {
	base := "http://" + s.ln.Addr().String()
	if len(s.allowed.public) > 0 {
		base = s.allowed.public[0]
	}
	return base + "/"
}

// handleHealth answers without a credential: it is a liveness probe, and the
// caller that needs it most is the one that has not signed in yet.
//
// It says nothing else. Everything a page wants to know about the daemon - the
// version, the default model, which features this build serves, whether it
// carries a UI at all - moved to /api/meta when that route arrived, because it
// is a description of the machine and there is no caller entitled to it before
// signing in.
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{"ok": true})
}

// allowlist is what this daemon answers to. The two lists are checked against
// two different headers and are not interchangeable: Host says which name the
// request arrived under, and Origin says which page sent it. A rebinding attack
// supplies an attacker's name in both, so both are matched exactly.
type allowlist struct {
	// hosts are accepted Host values, "host:port" as Go writes them.
	hosts []string
	// origins are accepted Origin values, scheme and all. A default port is
	// absent, because that is how a browser writes one.
	origins []string
	// public are the configured origins alone, in the order given, without the
	// loopback entries. The first is the address worth printing.
	public []string
}

// CheckBind reports whether a daemon could be asked to serve on this address
// under these origins. It touches nothing: no port is bound, no credential is
// generated, and no state is read.
//
// It exists so that a caller with expensive work to do first can find out that
// the daemon is going to refuse before doing it. `aigem web` loads the project
// - which runs the person's SessionStart hook and starts their MCP servers -
// and a typo in --addr that ends in a refusal must not have done that on its
// way to the error message.
//
// It is not the whole of what New checks. The port may be taken, and an address
// may resolve somewhere the string does not say; both need the listener. What
// it does catch is every refusal that comes from what the operator typed, which
// is the one worth catching early.
func CheckBind(addr string, origins []string) error {
	if addr == "" {
		addr = defaultAddr
	}
	// Before the address, so a malformed origin is reported even on a loopback
	// bind - where the address itself is never the problem.
	for _, o := range origins {
		if _, err := normalizeOrigin(o); err != nil {
			return err
		}
	}
	return checkBind(addr, origins)
}

// checkBind refuses an address the network can reach without being told the
// name it will be reached under.
//
// Serving anyway is worse than not serving: every allowlist the daemon could
// derive on its own names the bind address, a request from a phone arrives with
// the proxy's name, and the 403 that follows reads as a broken server rather
// than as a missing flag.
func checkBind(addr string, origins []string) error {
	// Before the origins are consulted: an address that is not one is a refusal
	// whatever else was given, and leaving it until after the short-circuit
	// below meant `--addr localhost --origin https://x` got as far as
	// net.Listen - which, for the caller that checks early, is after it has run
	// the operator's SessionStart hook.
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("web: listen address %q: %w", addr, err)
	}
	if len(origins) > 0 {
		return nil
	}
	if isLoopbackHost(host) {
		return nil
	}
	return fmt.Errorf("web: refusing to serve on %s without --origin: an address the "+
		"network can reach needs the public URL it is reached at (for example "+
		"--origin https://aigem.example.ts.net), because that is the only thing an "+
		"origin check can be made of; the alternative is a loopback bind with "+
		"`tailscale serve` or another reverse proxy in front of it", addr)
}

// checkBound is the guarantee checkBind can only approximate: whatever the
// address resolved to, a daemon with no stated origin has to be on a loopback
// interface.
func checkBound(addr net.Addr, origins []string) error {
	if len(origins) > 0 {
		return nil
	}
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("web: refusing to serve on %s: it is not a TCP address, "+
			"and the loopback rule cannot be checked against it", addr)
	}
	if tcp.IP.IsLoopback() {
		return nil
	}
	return fmt.Errorf("web: refusing to serve on %s: it resolved to an address the "+
		"network can reach; without --origin the daemon binds loopback only", addr)
}

// hostsFor builds the allowlist. Configured origins REPLACE the derived list
// rather than extending it: behind a proxy the bind address is not the name we
// are reached under, and leaving it allowed only widens what a rebinding attack
// may claim to be.
//
// The loopback names survive that replacement, and so do their origins - so a
// daemon bound to loopback behind a proxy is still reachable with curl on the
// machine, and the operator can still open it in a browser there. Neither
// weakens anything: a page on an attacker's host can send its own Origin, and it
// will never be one of these.
//
// A bind that is neither loopback nor a wildcard has no local name to keep, so
// with an origin stated it answers to that origin and nothing else - including
// from the machine it runs on.
func hostsFor(addr net.Addr, origins []string) (allowlist, error) {
	host, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		return allowlist{}, fmt.Errorf("web: bound address %q: %w", addr, err)
	}
	var out allowlist
	for _, o := range origins {
		norm, err := normalizeOrigin(o)
		if err != nil {
			return allowlist{}, err
		}
		u, err := url.Parse(norm)
		if err != nil {
			return allowlist{}, fmt.Errorf("web: origin %q: %w", o, err)
		}
		out.origins = append(out.origins, norm)
		out.public = append(out.public, norm)
		out.hosts = append(out.hosts, u.Host)
	}

	var local []string
	if len(origins) == 0 {
		// Nothing was stated, so the address this socket is on is the only name
		// there is - and checkBind has already refused anything but loopback.
		// With an origin stated it is deliberately left out: a daemon bound to a
		// LAN address and declared https-only must not also answer to
		// http://192.168.1.5:7777, which is what keeping it here used to do.
		local = append(local, net.JoinHostPort(host, port))
	}
	// The loopback names survive a stated origin - on a loopback or wildcard bind
	// they are what lets curl and a browser on the machine itself keep working
	// against a proxied daemon, and they are names no page on an attacker's host
	// can send. Only the ones this socket actually answers on, though:
	// allowlisting [::1] on a daemon bound to 127.0.0.1 alone names an origin any
	// other local process is free to bind and serve.
	//
	// "localhost" goes with the two addresses it resolves to and no other. A
	// daemon on 127.0.0.2 is not reachable as localhost, so allowing that origin
	// would name a page some neighbour on 127.0.0.1 is free to serve.
	switch {
	case host == "0.0.0.0" || host == "::":
		local = append(local, "127.0.0.1:"+port, "[::1]:"+port, "localhost:"+port)
	case host == "127.0.0.1" || host == "::1":
		local = append(local, net.JoinHostPort(host, port), "localhost:"+port)
	case isLoopbackHost(host):
		local = append(local, net.JoinHostPort(host, port))
	}
	for _, h := range local {
		if !slices.Contains(out.hosts, h) {
			out.hosts = append(out.hosts, h)
		}
		// Only http: nothing terminates TLS on the loopback interface here, and
		// an https origin for it would be one this daemon can never serve.
		if o := "http://" + h; !slices.Contains(out.origins, o) {
			out.origins = append(out.origins, o)
		}
	}
	return out, nil
}

// normalizeOrigin turns what the operator typed into the exact string a browser
// puts in the Origin header, and refuses anything that is not one.
//
// A URL with a path is the common mistake, and accepting it would mean an
// operator who pasted the address bar gets an allowlist entry that never
// matches - the failure this whole flag exists to stop being mysterious.
func normalizeOrigin(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("web: origin %q: %w", raw, err)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return "", fmt.Errorf("web: origin %q needs an http:// or https:// scheme", raw)
	case u.Host == "":
		return "", fmt.Errorf("web: origin %q names no host", raw)
	case u.User != nil:
		return "", fmt.Errorf("web: origin %q must not carry credentials", raw)
	case strings.HasSuffix(u.Host, ":"):
		return "", fmt.Errorf("web: origin %q ends in a colon with no port", raw)
	case u.Hostname() == "":
		return "", fmt.Errorf("web: origin %q names a port but no host", raw)
	case u.Path != "" && u.Path != "/", u.RawQuery != "", u.Fragment != "":
		return "", fmt.Errorf("web: origin %q must be a scheme and a host and nothing else "+
			"(for example https://aigem.example.ts.net)", raw)
	}
	// Lowercased, and without the default port: that is how a browser writes an
	// Origin, and an allowlist entry spelled any other way is one no request can
	// ever match - a 403 that reads as a broken server, which is the whole
	// failure this flag exists to prevent.
	host := strings.ToLower(u.Host)
	if p := u.Port(); (u.Scheme == "http" && p == "80") || (u.Scheme == "https" && p == "443") {
		host = strings.ToLower(u.Hostname())
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	// The same trailing root dot normalizeHost strips off an incoming Host. The
	// two have to agree: an allowlist entry keeping the dot could never match a
	// request that had it taken off, and one without it could never match a
	// browser that sent it in both headers.
	host = trimRootDot(host)
	// A browser sends an internationalised name in its punycode form, so an
	// allowlist entry holding the unicode one matches nothing, ever. Converting
	// here would mean depending on golang.org/x/net/idna for one flag; saying so
	// costs the operator one lookup and cannot be wrong.
	for _, r := range host {
		if r > unicode.MaxASCII {
			return "", fmt.Errorf("web: origin %q is not ASCII: give it in the punycode "+
				"form a browser sends (xn--...), or nothing will ever match it", raw)
		}
	}
	return u.Scheme + "://" + host, nil
}

// normalizeHost puts a Host header into the spelling the allowlist holds. A
// hostname is case-insensitive to the resolver and may carry a trailing root
// dot, and some clients send both; refusing either would be a 403 that reads as
// a broken server, which is the failure the allowlist exists to avoid.
func normalizeHost(raw string) string {
	h := strings.ToLower(strings.TrimSpace(raw))
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		return trimRootDot(h)
	}
	return net.JoinHostPort(trimRootDot(host), port)
}

// trimRootDot removes the trailing dot of a fully qualified name, and leaves
// everything else alone - an address is not a name, and "." is not a root dot
// with a name in front of it.
func trimRootDot(host string) string {
	if len(host) > 1 && strings.HasSuffix(host, ".") {
		return host[:len(host)-1]
	}
	return host
}

func methodNotAllowed(allow string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", allow)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// isLoopbackHost reports whether a bind host keeps the daemon off the network.
// The wildcard addresses are deliberately not loopback: binding one is how the
// daemon becomes reachable from the LAN in the first place.
func isLoopbackHost(host string) bool {
	// Hostnames are case-insensitive to the resolver, so refusing "Localhost"
	// would be a fail-closed wart rather than a control.
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// withSecurityHeaders applies the policy to every response, including the ones
// served straight out of the embedded filesystem.
func withSecurityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		securityHeaders(w.Header())
		h.ServeHTTP(w, r)
	})
}

func securityHeaders(h http.Header) {
	// The agent reads pages an attacker may have written and the UI renders model
	// output, so this is not defence in depth - it is what stops injected markup
	// from reaching anywhere. img-src and form-action are the load-bearing ones:
	// an <img> to an outside host and a <form> posting to one are both
	// exfiltration with no script involved. form-action does not fall back to
	// default-src, so it has to be named.
	h.Set("Content-Security-Policy",
		"default-src 'self'; img-src 'self' data:; connect-src 'self'; "+
			"form-action 'none'; frame-ancestors 'none'; base-uri 'none'; object-src 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

func writeJSON(w http.ResponseWriter, v any) {
	writeJSONStatus(w, http.StatusOK, v)
}

// writeJSONStatus answers with a status of its own.
//
// The header goes out before the status, because net/http snapshots the header
// block when the status is written and a Content-Type set after it is silently
// dropped - which is how a 201 ends up announcing itself as text/plain while
// every 200 on the same route is JSON.
func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status is already written by now, so a failure here has nowhere to go
	// but the connection, which the client sees as a short read.
	_ = json.NewEncoder(w).Encode(v)
}
