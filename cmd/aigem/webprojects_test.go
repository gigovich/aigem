package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gigovich/aigem/internal/gitx"
	"github.com/gigovich/aigem/internal/llm"
	"github.com/gigovich/aigem/internal/pathgrant"
	"github.com/gigovich/aigem/internal/pathutil"
	"github.com/gigovich/aigem/internal/runner"
	"github.com/gigovich/aigem/internal/store"
	"github.com/gigovich/aigem/internal/trust"
	"github.com/gigovich/aigem/internal/web"
)

func testProjects(t *testing.T, loadEnv func(context.Context, string) (*runner.Env, error)) *runner.Projects {
	t.Helper()
	if loadEnv == nil {
		loadEnv = func(ctx context.Context, dir string) (*runner.Env, error) {
			env, _, err := runner.Load(ctx, runner.Options{Cwd: dir})
			return env, err
		}
	}
	p, err := runner.NewProjects(runner.ProjectsConfig{LoadEnv: loadEnv})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// testRoot is a canonical root with the named sub-directories made under it.
func testRoot(t *testing.T, dirs ...string) string {
	t.Helper()
	root, err := pathutil.Canonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestOnlyDirectoriesUnderTheRootCanBeAdded(t *testing.T) {
	parent := testRoot(t, "root/app", "root/same", "rootless")
	root := filepath.Join(parent, "root")
	if err := os.Symlink(filepath.Join(parent, "rootless"), filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "same"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	b := newWebBackend(webBackendConfig{root: root, projects: testProjects(t, nil)})
	ctx := context.Background()

	if list, err := b.Projects(ctx); err != nil || len(list) != 0 {
		t.Fatalf("list = %+v, %v; want no projects", list, err)
	}
	added, err := b.AddProject(ctx, web.NewProject{Dir: "app"})
	if err != nil || added.Dir != filepath.Join(root, "app") {
		t.Fatalf("a relative dir = %+v, %v; want it joined to the root", added, err)
	}
	if _, err := b.AddProject(ctx, web.NewProject{Dir: root}); err != nil {
		t.Errorf("the root itself = %v, want it added", err)
	}
	if _, err := b.AddProject(ctx, web.NewProject{Dir: "link"}); err != nil {
		t.Fatal(err)
	}
	var refusal *web.Refusal
	if _, err := b.AddProject(ctx, web.NewProject{Dir: "same"}); !errors.As(err, &refusal) {
		t.Errorf("a directory added through a link and then directly = %v, want a refusal", err)
	}
	for _, dir := range []string{"..", "../rootless", "out", filepath.Join(parent, "rootless"), "missing"} {
		_, err := b.AddProject(ctx, web.NewProject{Dir: dir})
		if !errors.As(err, &refusal) || strings.HasPrefix(err.Error(), "runner:") {
			t.Errorf("%s = %v, want a refusal without the package prefix", dir, err)
		}
	}
	if unavailable := newWebBackend(webBackendConfig{}).Unavailable(); !contains(unavailable, "projects") {
		t.Errorf("a backend with no registry withdraws %v, want projects among them", unavailable)
	}
}

func TestDirsListsVisibleSubdirectoriesUnderTheRoot(t *testing.T) {
	root := testRoot(t, "b/x", "a/.git", ".hidden", "c")
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "c"), filepath.Join(root, "in")); err != nil {
		t.Fatal(err)
	}
	b := newWebBackend(webBackendConfig{root: root, projects: testProjects(t, nil)})
	ctx := context.Background()

	got, err := b.Dirs(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, d := range got.Dirs {
		names = append(names, d.Name)
	}
	if got.Root != root || got.Path != "" || strings.Join(names, " ") != "a b c in" || !got.Dirs[0].Git ||
		got.Dirs[1].Git || got.Truncated {
		t.Errorf("listing = %+v", got)
	}
	if got, err := b.Dirs(ctx, "b"); err != nil || got.Path != "b" || len(got.Dirs) != 1 {
		t.Errorf("b = %+v, %v; want x", got, err)
	}
	var refusal *web.Refusal
	for _, p := range []string{"..", "out", "/", "missing"} {
		if _, err := b.Dirs(ctx, p); !errors.As(err, &refusal) {
			t.Errorf("%s = %v, want a refusal", p, err)
		}
	}
}

func TestDirsStopsAtTheCap(t *testing.T) {
	root := testRoot(t)
	for i := range maxDirs + 1 {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("d%04d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b := newWebBackend(webBackendConfig{root: root, projects: testProjects(t, nil)})
	got, err := b.Dirs(context.Background(), "")
	if err != nil || len(got.Dirs) != maxDirs || !got.Truncated {
		t.Errorf("listing = %d dirs, truncated %v, %v; want %d and truncated",
			len(got.Dirs), got.Truncated, err, maxDirs)
	}
}

func TestWebRootIsCanonicalAndADirectory(t *testing.T) {
	dir := testRoot(t, "real")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "real"), link); err != nil {
		t.Fatal(err)
	}
	if got, err := webRoot(link); err != nil || got != filepath.Join(dir, "real") {
		t.Errorf("webRoot(link) = %q, %v; want the target", got, err)
	}
	t.Chdir(filepath.Join(dir, "real"))
	if got, err := webRoot(""); err != nil || got != filepath.Join(dir, "real") {
		t.Errorf("webRoot(\"\") = %q, %v; want the working directory", got, err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{file, filepath.Join(dir, "missing")} {
		if _, err := webRoot(bad); err == nil {
			t.Errorf("webRoot(%s) succeeded, want a refusal", bad)
		}
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// testProjectRuns is the daemon's own rule in miniature: a run opened in a
// project retains it, and gives it back when the run closes.
func testProjectRuns(t *testing.T, projects *runner.Projects) *runner.Runs {
	t.Helper()
	env, _, err := runner.Load(context.Background(), runner.Options{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.Close)
	runs, err := runner.NewRuns(runner.RunsConfig{
		Open: func(ctx context.Context, req runner.RunRequest) (*runner.Session, runner.Opened, error) {
			reg, err := env.NewTools()
			if err != nil {
				return nil, runner.Opened{}, err
			}
			opened := runner.Opened{Model: "test/model", Root: env.Cwd}
			if req.ProjectID != "" {
				projectEnv, release, err := projects.Retain(ctx, req.ProjectID)
				if err != nil {
					return nil, runner.Opened{}, err
				}
				opened.Root, opened.Release = projectEnv.Cwd, release
			}
			s := runner.NewSession(runner.Spec{
				Mode: req.Mode, Tools: reg, Title: req.Title,
				Backend: llm.NewRef(llm.New("http://127.0.0.1:9", "t")),
			})
			return s, opened, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runs.Close)
	return runs
}

func TestRemovingAProjectWithAnOpenRunIsAConflict(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	projects := testProjects(t, nil)
	root := testRoot(t)
	b := newWebBackend(webBackendConfig{root: root, runs: testProjectRuns(t, projects), projects: projects})
	added, err := b.AddProject(context.Background(), web.NewProject{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	run, err := b.OpenRun(context.Background(), web.NewRun{ProjectID: added.ID})
	if err != nil {
		t.Fatal(err)
	}
	if run.ProjectID != added.ID {
		t.Errorf("the run reports project %q, want %q", run.ProjectID, added.ID)
	}
	if err := b.RemoveProject(context.Background(), added.ID); !errors.Is(err, web.ErrConflict) {
		t.Fatalf("remove with an open run = %v, want ErrConflict", err)
	}
	// A live run is refused the delete; it settles first, the way the stop and
	// pause buttons settle it.
	if err := b.StopRun(context.Background(), run.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.RemoveRun(context.Background(), run.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.RemoveProject(context.Background(), added.ID); err != nil {
		t.Fatalf("remove after the run was deleted = %v", err)
	}
	if err := b.RemoveProject(context.Background(), added.ID); !errors.Is(err, web.ErrNoProject) {
		t.Errorf("a second remove = %v, want ErrNoProject", err)
	}
}

// A project the daemon could not load is still a project: the row carries the
// reason, so the person can see what to fix rather than an empty list.
func TestAProjectThatCannotLoadIsStillListedWithItsReason(t *testing.T) {
	failing := func(context.Context, string) (*runner.Env, error) {
		return nil, errors.New("the SessionStart hook exited 1")
	}
	root := testRoot(t)
	b := newWebBackend(webBackendConfig{root: root, projects: testProjects(t, failing)})
	added, err := b.AddProject(context.Background(), web.NewProject{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Skills(context.Background(), added.ID); err == nil {
		t.Fatal("the skills of a project that cannot load = no error, want the load error")
	}
	list, err := b.Projects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].LoadError == "" || list[0].Created.IsZero() {
		t.Errorf("list = %+v, want the project with its reason and when it was added", list)
	}
}

func TestTheAdapterClassifiesWhatTheProjectRegistryReports(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   error
		want error
	}{
		{"no project", runner.ErrNoProject, web.ErrNoProject},
		{"in use", runner.ErrProjectInUse, web.ErrConflict},
		{"shutting down", runner.ErrProjectsClosed, runner.ErrProjectsClosed},
	} {
		if got := webProjectError(tc.in); !errors.Is(got, tc.want) {
			t.Errorf("%s: webProjectError(%v) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestSkillsAreReadFromTheProjectNamed(t *testing.T) {
	root := testRoot(t, "other")
	other := filepath.Join(root, "other")
	writeProjectSkill(t, other, "theirs")
	b := newWebBackend(webBackendConfig{root: root, projects: testProjects(t, nil)})
	added, err := b.AddProject(context.Background(), web.NewProject{Dir: other})
	if err != nil {
		t.Fatal(err)
	}

	var refusal *web.Refusal
	if _, err := b.Skills(context.Background(), ""); !errors.As(err, &refusal) {
		t.Fatalf("skills with no project = %v, want a refusal", err)
	}
	theirs, err := b.Skills(context.Background(), added.ID)
	if err != nil || theirs.Pending == nil || !contains(theirs.Pending.Names, "theirs") {
		t.Fatalf("the project's skills = %+v, %v; want theirs pending", theirs, err)
	}
	if _, err := b.Skills(context.Background(), "PRJ-9"); !errors.Is(err, web.ErrNoProject) {
		t.Errorf("an unknown project = %v, want ErrNoProject", err)
	}
	if _, err := b.Commands(context.Background(), added.ID); err != nil {
		t.Errorf("commands for the project = %v", err)
	}
}

func TestOpenRunResolvesTheProjectBeforeTheModel(t *testing.T) {
	failing := func(context.Context, string) (*runner.Env, error) {
		return nil, errors.New("the SessionStart hook exited 1")
	}
	projects := testProjects(t, failing)
	added, err := projects.Add(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	rt := &webRuntime{models: sharedModels(defaultModelRegistry()), projects: projects}
	_, _, err = rt.openRun(context.Background(), runner.RunRequest{ProjectID: "PRJ-9"})
	if !errors.Is(err, runner.ErrNoProject) {
		t.Errorf("an unknown project = %v, want ErrNoProject", err)
	}
	_, _, err = rt.openRun(context.Background(), runner.RunRequest{ProjectID: added.ID})
	if err == nil || !strings.Contains(err.Error(), "SessionStart hook exited 1") {
		t.Errorf("a project that cannot load = %v, want the load error", err)
	}
	if v, _ := projects.Get(added.ID); v.LoadError == "" {
		t.Error("the failure was not recorded on the project")
	}
}

func TestUpdatingAProjectSetsItsDispatcher(t *testing.T) {
	ctx := context.Background()
	root := testRoot(t)
	b := newWebBackend(webBackendConfig{root: root, projects: testProjects(t, nil)})
	added, err := b.AddProject(ctx, web.NewProject{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	slots, paused := 2, true
	got, err := b.UpdateProject(ctx, added.ID, web.ProjectPatch{Slots: &slots})
	if err != nil || got.Slots != 2 || got.Paused {
		t.Fatalf("slots = %+v, %v", got, err)
	}
	if got, err = b.UpdateProject(ctx, added.ID, web.ProjectPatch{Paused: &paused}); err != nil ||
		got.Slots != 2 || !got.Paused {
		t.Fatalf("pause = %+v, %v", got, err)
	}
	on := true
	if got, err = b.UpdateProject(ctx, added.ID, web.ProjectPatch{Shell: &on}); err != nil ||
		!got.Shell || got.ShellForced || !got.Paused {
		t.Fatalf("shell = %+v, %v", got, err)
	}
	if list, _ := b.Projects(ctx); list[len(list)-1].Slots != 2 || !list[len(list)-1].Paused {
		t.Errorf("listed = %+v", list)
	}
	bad := 9
	_, err = b.UpdateProject(ctx, added.ID, web.ProjectPatch{Slots: &bad})
	var refusal *web.Refusal
	if !errors.As(err, &refusal) || err.Error() != "slots must be between 0 and 8" {
		t.Errorf("slots 9 = %v, want a refusal without the package prefix", err)
	}
	if _, err := b.UpdateProject(ctx, "PRJ-9", web.ProjectPatch{Slots: &slots}); !errors.Is(err,
		web.ErrNoProject) {
		t.Errorf("unknown project = %v, want web.ErrNoProject", err)
	}
}

func TestAddProjectCanInitAGitRepository(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	root := testRoot(t, "plain", "fresh")
	b := newWebBackend(webBackendConfig{root: root, projects: testProjects(t, nil)})
	ctx := context.Background()
	if _, err := b.AddProject(ctx, web.NewProject{Dir: "plain"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "plain", ".git")); err == nil {
		t.Error("a project added without gitInit became a repository")
	}
	if _, err := b.AddProject(ctx, web.NewProject{Dir: "fresh", GitInit: true}); err != nil {
		t.Fatal(err)
	}
	if got := gitx.MainBranch(ctx, filepath.Join(root, "fresh")); got != "main" {
		t.Errorf("main branch = %q, want main", got)
	}
}

func settingsBackend(t *testing.T) (*webBackend, string, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := testRoot(t, "app/.git")
	dir := filepath.Join(root, "app")
	if err := os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	b := newWebBackend(webBackendConfig{
		root: root, projects: testProjects(t, nil),
		activity: store.NewLog[web.Activity](filepath.Join(t.TempDir(), "activity.jsonl")),
	})
	added, err := b.AddProject(context.Background(), web.NewProject{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	return b, added.ID, dir
}

func writeProjectHooks(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, ".aigem", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	hooks := `{"hooks":{"PreToolUse":[{"matcher":"bash","hooks":[{"type":"command","command":"true"}]}]}}`
	if err := os.WriteFile(path, []byte(hooks), 0o644); err != nil {
		t.Fatal(err)
	}
}

func activityKinds(t *testing.T, b *webBackend) []string {
	t.Helper()
	feed, err := b.Activity(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, a := range feed {
		kinds = append(kinds, a.Kind+":"+a.Text)
	}
	return kinds
}

func TestUpdateProjectRename(t *testing.T) {
	b, id, _ := settingsBackend(t)
	name := "Renamed"
	got, err := b.UpdateProject(context.Background(), id, web.ProjectPatch{Name: &name})
	if err != nil || got.Name != "Renamed" {
		t.Fatalf("rename = %+v, %v", got, err)
	}
	if kinds := activityKinds(t, b); !contains(kinds, "project.renamed:Renamed project "+id+" to Renamed") {
		t.Errorf("activity = %v, want the rename", kinds)
	}
}

func TestApproveHooksReloads(t *testing.T) {
	b, id, dir := settingsBackend(t)
	writeProjectHooks(t, dir)
	ctx := context.Background()
	before, err := b.envFor(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := b.ProjectTrust(ctx, id)
	if err != nil || tr.Hooks == nil || tr.Hooks.State != "pending" || len(tr.Hooks.Hooks["PreToolUse"]) != 1 {
		t.Fatalf("trust = %+v, %v", tr, err)
	}
	res, err := b.ApproveHooks(ctx, id, web.TrustApproval{Fingerprint: tr.Hooks.Fingerprint})
	if err != nil || res.OpenRuns != 0 {
		t.Fatalf("approve = %+v, %v", res, err)
	}
	if tr, _ = b.ProjectTrust(ctx, id); tr.Hooks.State != "allowed" {
		t.Errorf("state = %s, want allowed", tr.Hooks.State)
	}
	after, err := b.envFor(ctx, id)
	if err != nil || after == before {
		t.Errorf("env after approval = %p, %v; want a new one", after, err)
	}
	if kinds := activityKinds(t, b); !contains(kinds, "project.trusted:Approved hooks for app") {
		t.Errorf("activity = %v, want the approval", kinds)
	}
}

func TestApproveHooksChanged(t *testing.T) {
	b, id, dir := settingsBackend(t)
	writeProjectHooks(t, dir)
	_, err := b.ApproveHooks(context.Background(), id, web.TrustApproval{Fingerprint: "stale"})
	var refusal *web.Refusal
	if !errors.As(err, &refusal) || err.Error() != trust.ErrChanged.Error() {
		t.Errorf("a stale fingerprint = %v, want a refusal saying %q", err, trust.ErrChanged)
	}
	_, err = b.ApproveMCP(context.Background(), id, "nope", web.TrustApproval{Fingerprint: "x"})
	if !errors.As(err, &refusal) {
		t.Errorf("an unknown MCP server = %v, want a refusal", err)
	}
}

func TestForgetPathGrantOutsideProject(t *testing.T) {
	b, id, dir := settingsBackend(t)
	data := t.TempDir()
	if err := pathgrant.Add(dir, data); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, err := b.ForgetPathGrants(ctx, id, web.ForgetPaths{Root: "../x", Dir: data})
	var refusal *web.Refusal
	if !errors.As(err, &refusal) {
		t.Errorf("a root outside the project = %v, want a refusal", err)
	}
	grants, err := b.PathGrants(ctx, id)
	if err != nil || len(grants) != 1 || grants[0].Root != "." {
		t.Fatalf("grants = %+v, %v; want the one grant kept", grants, err)
	}
	if n, err := b.ForgetPathGrants(ctx, id, web.ForgetPaths{Root: ".", Dir: grants[0].Dir}); err != nil || n != 1 {
		t.Errorf("forget = %d, %v; want 1", n, err)
	}
}

func TestApproveMCPReloads(t *testing.T) {
	b, id, dir := settingsBackend(t)
	mcpJSON := `{"mcpServers":{"api":{"url":"http://127.0.0.1:1/mcp","oauth":true,"disabled":true,` +
		`"autoApprove":["read"]}}}`
	if err := os.WriteFile(filepath.Join(dir, ".mcp.json"), []byte(mcpJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, release, err := b.projects.Retain(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	tr, err := b.ProjectTrust(ctx, id)
	if err != nil || len(tr.MCP) != 1 {
		t.Fatalf("trust = %+v, %v; want one MCP server", tr, err)
	}
	s := tr.MCP[0]
	if s.State != "pending" || s.PolicyState != "pending" || !s.OAuth || !s.Disabled || s.Transport != "http" {
		t.Fatalf("server = %+v, want a pending http server with oauth and disabled", s)
	}
	res, err := b.ApproveMCP(ctx, id, "api", web.TrustApproval{Fingerprint: s.Fingerprint, Policy: s.PolicyFingerprint})
	if err != nil || res.OpenRuns != 1 {
		t.Fatalf("approve = %+v, %v; want one open run", res, err)
	}
	if tr, err = b.ProjectTrust(ctx, id); err != nil || tr.MCP[0].State != "allowed" ||
		tr.MCP[0].PolicyState != "allowed" {
		t.Errorf("after approval = %+v, %v; want the server and its policy allowed", tr, err)
	}
	if kinds := activityKinds(t, b); !contains(kinds, "project.trusted:Approved MCP server api for app") {
		t.Errorf("activity = %v, want the approval", kinds)
	}
}

func TestForgetPathGrantFromAWorktree(t *testing.T) {
	b, id, dir := settingsBackend(t)
	worktree := filepath.Join(dir, ".aigem", "worktrees", "T-1")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := pathgrant.Add(worktree, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	grants, err := b.PathGrants(ctx, id)
	if err != nil || len(grants) != 1 || grants[0].Root != ".aigem/worktrees/T-1" {
		t.Fatalf("grants = %+v, %v; want one grant rooted at the worktree", grants, err)
	}
	n, err := b.ForgetPathGrants(ctx, id, web.ForgetPaths{Root: grants[0].Root, Dir: grants[0].Dir})
	if err != nil || n != 1 {
		t.Fatalf("forget = %d, %v; want 1", n, err)
	}
	if grants, err = b.PathGrants(ctx, id); err != nil || len(grants) != 0 {
		t.Errorf("grants after forget = %+v, %v; want none", grants, err)
	}
}
