package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gigovich/aigem/internal/gitx"
	"github.com/gigovich/aigem/internal/hooks"
	"github.com/gigovich/aigem/internal/mcp"
	"github.com/gigovich/aigem/internal/pathgrant"
	"github.com/gigovich/aigem/internal/pathutil"
	"github.com/gigovich/aigem/internal/runner"
	"github.com/gigovich/aigem/internal/trust"
	"github.com/gigovich/aigem/internal/web"
)

// The project half of the backend: the registry's answers translated, and the
// one question every scoped route asks - which environment a project id means.

// projectReposTimeout bounds one discovery: it stats the project directory and
// shells out to git once per checkout it finds.
const projectReposTimeout = 5 * time.Second

func (b *webBackend) Projects(context.Context) ([]web.Project, error) {
	if b.projects == nil {
		return nil, web.ErrUnavailable
	}
	out := []web.Project{}
	for _, v := range b.projects.List() {
		out = append(out, webProject(v))
	}
	return out, nil
}

func (b *webBackend) AddProject(ctx context.Context, req web.NewProject) (web.Project, error) {
	if b.projects == nil {
		return web.Project{}, web.ErrUnavailable
	}
	dir, err := b.underRoot(req.Dir)
	if err != nil {
		return web.Project{}, err
	}
	v, err := b.projects.Add(dir, req.Name)
	if err != nil {
		return web.Project{}, webProjectError(err)
	}
	if req.GitInit && !isRepo(dir) {
		if err := gitx.Init(ctx, dir); err != nil {
			_ = b.projects.Remove(v.ID)
			return web.Project{}, web.Refuse(err)
		}
	}
	b.recordActivity(web.Activity{Kind: "project.added", Text: "Added project " + v.Name})
	return webProject(v), nil
}

func (b *webBackend) RemoveProject(_ context.Context, id string) error {
	if b.projects == nil {
		return web.ErrUnavailable
	}
	if err := b.projects.Remove(id); err != nil {
		return webProjectError(err)
	}
	b.skillMu.Lock()
	b.forgetPendingLocked(id)
	b.skillMu.Unlock()
	b.recordActivity(web.Activity{Kind: "project.removed", Text: "Removed project " + id})
	return nil
}

func (b *webBackend) UpdateProject(_ context.Context, id string, req web.ProjectPatch) (
	web.Project, error,
) {
	if b.projects == nil {
		return web.Project{}, web.ErrUnavailable
	}
	if req.Name != nil {
		old, err := b.projects.Get(id)
		if err != nil {
			return web.Project{}, webProjectError(err)
		}
		v, err := b.projects.Rename(id, *req.Name)
		if err != nil {
			return web.Project{}, webProjectError(err)
		}
		b.recordActivity(web.Activity{Kind: "project.renamed", Text: "Renamed project " + old.Name + " to " + v.Name})
	}
	v, err := b.projects.SetDispatch(id, req.Slots, req.Paused, req.Shell)
	if err != nil {
		return web.Project{}, webProjectError(err)
	}
	return webProject(v), nil
}

func (b *webBackend) projectView(id string) (runner.ProjectView, error) {
	if b.projects == nil {
		return runner.ProjectView{}, web.ErrUnavailable
	}
	v, err := b.projects.Get(id)
	if err != nil {
		return runner.ProjectView{}, webProjectError(err)
	}
	return v, nil
}

func (b *webBackend) ProjectTrust(_ context.Context, id string) (web.ProjectTrust, error) {
	v, err := b.projectView(id)
	if err != nil {
		return web.ProjectTrust{}, err
	}
	insp, err := hooks.Inspect(v.Dir)
	if err != nil {
		return web.ProjectTrust{}, err
	}
	var out web.ProjectTrust
	if insp.Fingerprint != "" {
		out.Hooks = &web.HookTrust{
			Hooks: webHooks(insp.Hooks), Disabled: insp.Disabled,
			Fingerprint: insp.Fingerprint, State: string(insp.State),
		}
	}
	servers, warns := mcp.ProjectServers(v.Dir)
	for _, w := range warns {
		slog.Warn("a project MCP server could not be inspected", "project", id, "err", w)
	}
	for _, s := range servers {
		c := s.Config
		out.MCP = append(out.MCP, web.MCPTrust{
			Name: s.Name, Transport: s.Transport, Command: c.Command, Args: c.Args, Env: c.Env, URL: c.URL,
			Headers: c.Headers, AutoApprove: c.AutoApprove, Fingerprint: s.Fingerprint, State: string(s.State),
			PolicyFingerprint: s.PolicyFingerprint, PolicyState: string(s.PolicyState),
		})
	}
	return out, nil
}

func webHooks(in map[string][]hooks.Matcher) map[string][]web.HookMatcher {
	out := make(map[string][]web.HookMatcher, len(in))
	for event, matchers := range in {
		for _, m := range matchers {
			wm := web.HookMatcher{Matcher: m.Matcher}
			for _, h := range m.Hooks {
				wm.Hooks = append(wm.Hooks, web.HookDef{
					Type: h.Type, Command: h.Command, Args: h.Args, Shell: h.Shell, Timeout: h.Timeout,
				})
			}
			out[event] = append(out[event], wm)
		}
	}
	return out
}

func (b *webBackend) ApproveHooks(_ context.Context, id string, req web.TrustApproval) (web.TrustResult, error) {
	return b.approveTrust(id, "Approved hooks for ", func(dir string) error {
		return hooks.Approve(dir, req.Fingerprint)
	})
}

func (b *webBackend) ApproveMCP(_ context.Context, id, server string, req web.TrustApproval) (
	web.TrustResult, error,
) {
	return b.approveTrust(id, "Approved MCP server "+server+" for ", func(dir string) error {
		return mcp.ApproveServer(dir, server, req.Fingerprint, req.Policy)
	})
}

// approveTrust approves through approve, then reloads the project so its next run sees the decision.
func (b *webBackend) approveTrust(id, what string, approve func(dir string) error) (web.TrustResult, error) {
	v, err := b.projectView(id)
	if err != nil {
		return web.TrustResult{}, err
	}
	if err := approve(v.Dir); err != nil {
		if errors.Is(err, trust.ErrChanged) || errors.Is(err, mcp.ErrNoServer) {
			return web.TrustResult{}, web.Refuse(err)
		}
		return web.TrustResult{}, err
	}
	open, err := b.projects.Reload(id)
	if err != nil {
		return web.TrustResult{}, webProjectError(err)
	}
	b.recordActivity(web.Activity{Kind: "project.trusted", Text: what + v.Name})
	return web.TrustResult{OpenRuns: open}, nil
}

func (b *webBackend) PathGrants(_ context.Context, id string) ([]web.PathGrant, error) {
	v, err := b.projectView(id)
	if err != nil {
		return nil, err
	}
	dir, err := pathutil.Canonical(v.Dir)
	if err != nil {
		return nil, web.Refuse(err)
	}
	grants, err := pathgrant.ListUnder(dir)
	if err != nil {
		return nil, err
	}
	out := make([]web.PathGrant, 0, len(grants))
	for _, g := range grants {
		root, err := filepath.Rel(dir, g.Project)
		if err != nil {
			return nil, err
		}
		out = append(out, web.PathGrant{Root: filepath.ToSlash(root), Dir: g.Dir, GrantedAt: g.GrantedAt})
	}
	return out, nil
}

func (b *webBackend) ForgetPathGrants(_ context.Context, id string, req web.ForgetPaths) (int, error) {
	v, err := b.projectView(id)
	if err != nil {
		return 0, err
	}
	if req.All {
		return pathgrant.ForgetUnder(v.Dir)
	}
	dir, err := pathutil.Canonical(v.Dir)
	if err != nil {
		return 0, web.Refuse(err)
	}
	root, err := pathutil.Canonical(filepath.Join(dir, filepath.FromSlash(req.Root)))
	if err != nil || !pathutil.Within(dir, root) {
		return 0, web.Refuse(fmt.Errorf("%s is not inside the project", req.Root))
	}
	ok, err := pathgrant.Forget(root, req.Dir)
	if err != nil || !ok {
		return 0, err
	}
	return 1, nil
}

func (b *webBackend) ProjectRepos(ctx context.Context, id string) ([]web.Repository, error) {
	if b.projects == nil {
		return nil, web.ErrUnavailable
	}
	// Discovery stats a directory tree and shells out to git per checkout, and
	// the project directory is whatever the person named.
	ctx, cancel := context.WithTimeout(ctx, projectReposTimeout)
	defer cancel()
	repos, err := b.projects.Repositories(ctx, id)
	if err != nil {
		return nil, webProjectError(err)
	}
	out := make([]web.Repository, 0, len(repos))
	for _, r := range repos {
		out = append(out, web.Repository{Name: r.Name, Dir: r.Dir, Main: r.Main})
	}
	return out, nil
}

// maxDirs bounds one listing: the form shows a tree a person reads, and a
// directory holding more than this is not one anybody picks a project from.
// maxScanned bounds the entries read to find them, files included.
const (
	maxDirs    = 1000
	maxScanned = 10000
)

func (b *webBackend) Dirs(ctx context.Context, path string) (web.DirListing, error) {
	if b.projects == nil {
		return web.DirListing{}, web.ErrUnavailable
	}
	dir, err := b.underRoot(path)
	if err != nil {
		return web.DirListing{}, err
	}
	f, err := os.Open(dir)
	if err != nil {
		return web.DirListing{}, web.Refuse(err)
	}
	defer func() { _ = f.Close() }()
	rel, _ := filepath.Rel(b.root, dir)
	if rel == "." {
		rel = ""
	}
	out := web.DirListing{Root: b.root, Path: filepath.ToSlash(rel)}
	for scanned := 0; ; {
		if scanned >= maxScanned || len(out.Dirs) > maxDirs {
			out.Truncated = true
			break
		}
		if err := ctx.Err(); err != nil {
			return web.DirListing{}, err
		}
		batch, err := f.ReadDir(256)
		scanned += len(batch)
		for _, e := range batch {
			if strings.HasPrefix(e.Name(), ".") {
				continue
			}
			full := filepath.Join(dir, e.Name())
			// A link is listed only when it leads to a directory the root allows.
			if e.Type()&os.ModeSymlink != 0 {
				target, err := b.underRoot(full)
				if err != nil {
					continue
				}
				if info, err := os.Stat(target); err != nil || !info.IsDir() {
					continue
				}
			} else if !e.IsDir() {
				continue
			}
			out.Dirs = append(out.Dirs, web.Dir{Name: e.Name(), Git: isRepo(full)})
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return web.DirListing{}, web.Refuse(err)
		}
	}
	slices.SortFunc(out.Dirs, func(a, b web.Dir) int { return strings.Compare(a.Name, b.Name) })
	if len(out.Dirs) > maxDirs {
		out.Dirs = out.Dirs[:maxDirs]
	}
	return out, nil
}

func isRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// underRoot resolves a path the page sent - relative to the root, or absolute
// - and refuses one that is not the root or beneath it. A symlink repointed
// after the check is not guarded against: the person picking is the one who
// could repoint it.
func (b *webBackend) underRoot(p string) (string, error) {
	if !filepath.IsAbs(p) {
		p = filepath.Join(b.root, filepath.FromSlash(p))
	}
	dir, err := pathutil.Canonical(p)
	if err != nil {
		return "", web.Refuse(err)
	}
	if !pathutil.Within(b.root, dir) {
		return "", web.Refuse(fmt.Errorf("only directories under %s can be used", b.root))
	}
	return dir, nil
}

// projectEnv is the one rule for what a project id means, shared by the read
// routes and by a run being opened: the project's environment, loaded on first
// use. A retained environment holds the project open - Remove refuses it until
// the returned func is called - and the returned func is safe to call on any
// path.
func projectEnv(ctx context.Context, projects *runner.Projects, id string, retain bool) (
	*runner.Env, func(), error,
) {
	nothing := func() {}
	switch {
	case id == "":
		return nil, nothing, web.Refuse(errors.New("choose a project first"))
	case projects == nil:
		return nil, nothing, web.Refuse(errors.New("this daemon serves no projects"))
	case retain:
		env, release, err := projects.Retain(ctx, id)
		if err != nil {
			return nil, nothing, err
		}
		return env, release, nil
	default:
		env, err := projects.Env(ctx, id)
		return env, nothing, err
	}
}

// envFor is projectEnv for a read route, with the registry's answer translated
// into the statuses internal/web knows.
func (b *webBackend) envFor(ctx context.Context, project string) (*runner.Env, error) {
	env, _, err := projectEnv(ctx, b.projects, project, false)
	if err != nil {
		return nil, webProjectError(err)
	}
	return env, nil
}

func webProject(v runner.ProjectView) web.Project {
	return web.Project{
		ID: v.ID, Name: v.Name, Dir: v.Dir, Created: v.Created, LoadError: v.LoadError,
		Slots: v.Slots, Paused: v.Paused, Shell: v.Shell, ShellForced: v.ShellForced,
	}
}

// webProjectError classifies what the registry reports. A bad directory and a
// load that failed are both sentences for the person who typed the path.
func webProjectError(err error) error {
	switch {
	case errors.Is(err, runner.ErrNoProject):
		return web.ErrNoProject
	case errors.Is(err, runner.ErrProjectInUse):
		return web.Conflict("this project has an open run; delete it first")
	case errors.Is(err, runner.ErrProjectsClosed):
		return err
	default:
		return web.Refuse(err)
	}
}
