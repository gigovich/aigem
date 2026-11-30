package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// projectsBackend is the fake behind the project routes: a map, and the last
// project each skills call was asked about, so a test can tell the query
// string reached the seam.
type projectsBackend struct {
	// Every phase-one seam as well, so the feature map this fake produces is
	// the whole list a daemon offers.
	*phaseBackend
	projects []Project
	repos    map[string][]Repository
	openRun  string
	addErr   error
	askedFor []string
}

// Every method takes the fake's lock: the handlers run on the server's
// goroutines, and a test reads what they recorded.
func (b *projectsBackend) Projects(context.Context) ([]Project, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.projects, nil
}

func (b *projectsBackend) AddProject(_ context.Context, req NewProject) (Project, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.addErr != nil {
		return Project{}, b.addErr
	}
	p := Project{ID: "PRJ-1", Name: req.Name, Dir: req.Dir}
	if p.Name == "" {
		p.Name = "thing"
	}
	b.projects = append(b.projects, p)
	return p, nil
}

func (b *projectsBackend) RemoveProject(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if id == b.openRun {
		return Conflict("this project has an open run; delete it first")
	}
	for i, p := range b.projects {
		if p.ID == id {
			b.projects = append(b.projects[:i], b.projects[i+1:]...)
			return nil
		}
	}
	return ErrNoProject
}

func (b *projectsBackend) ProjectRepos(_ context.Context, id string) ([]Repository, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range b.projects {
		if p.ID == id {
			return b.repos[id], nil
		}
	}
	return nil, ErrNoProject
}

func (b *projectsBackend) Dirs(_ context.Context, path string) (DirListing, error) {
	if path == "../out" {
		return DirListing{}, Refuse(errors.New("../out is outside the root"))
	}
	return DirListing{Root: "/home/dev", Path: path, Dirs: []Dir{{Name: "api", Git: true}}}, nil
}

func (b *projectsBackend) asked(what string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.askedFor = append(b.askedFor, what)
}

func (b *projectsBackend) Skills(_ context.Context, project string) (Skills, error) {
	b.asked("skills:" + project)
	return Skills{}, nil
}

func (b *projectsBackend) Skill(_ context.Context, project, name string) (Skill, error) {
	b.asked("skill:" + project + ":" + name)
	return Skill{SkillSummary: SkillSummary{Name: name}}, nil
}

func (b *projectsBackend) TrustSkills(_ context.Context, project string) (SkillApproval, error) {
	b.asked("trust:" + project)
	return SkillApproval{}, nil
}

func (b *projectsBackend) Commands(_ context.Context, project string) ([]Command, error) {
	b.asked("commands:" + project)
	return nil, nil
}

func newProjectsServer(t *testing.T) (*Server, *projectsBackend) {
	t.Helper()
	b := &projectsBackend{
		phaseBackend: &phaseBackend{fakeBackend: &fakeBackend{}},
		repos:        map[string][]Repository{"PRJ-1": {{Name: "api", Dir: "/p/api", Main: "main"}}},
	}
	srv := newTestServer(t, Config{Backend: b})
	return srv, b
}

func TestTheFeatureMapNamesProjects(t *testing.T) {
	srv, _ := newProjectsServer(t)
	_, body := getMeta(t, srv)
	want := []string{
		"activity", "commands", "controlSocket", "models", "projects", "providerLogin", "runs",
		"skills", "usage",
	}
	for _, name := range want {
		if !body.Features[name] {
			t.Errorf("the feature map does not name %q, so a page hides that screen", name)
		}
	}
	if len(body.Features) != len(want) {
		t.Errorf("features = %v, want exactly %v", body.Features, want)
	}
}

func TestProjectsAreListedAndAddedAndTheDaemonsSentenceIsShown(t *testing.T) {
	srv, b := newProjectsServer(t)
	list := decode[[]Project](t, api(t, srv, http.MethodGet, "/api/projects", ""))
	if len(list) != 0 {
		t.Fatalf("list = %+v, want an empty array", list)
	}

	res := api(t, srv, http.MethodPost, "/api/projects", `{"dir":"/home/dev/thing"}`)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201: %s", res.StatusCode, readBody(t, res))
	}
	if got := decode[Project](t, res); got.ID != "PRJ-1" || got.Dir != "/home/dev/thing" {
		t.Errorf("added = %+v", got)
	}

	res = api(t, srv, http.MethodPost, "/api/projects", `{"name":"no dir"}`)
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(readBody(t, res), "dir is required") {
		t.Errorf("a body with no dir = %d, want 400 saying dir is required", res.StatusCode)
	}

	b.mu.Lock()
	b.addErr = Refuse(errors.New("cannot add that project: /nope is not a directory"))
	b.mu.Unlock()
	res = api(t, srv, http.MethodPost, "/api/projects", `{"dir":"/nope"}`)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("a refusal = %d, want 400", res.StatusCode)
	}
	if body := readBody(t, res); !strings.Contains(body, "/nope is not a directory") {
		t.Errorf("body = %q, want the daemon's own sentence", body)
	}
}

func TestRemovingAProjectAnswersForEachState(t *testing.T) {
	srv, b := newProjectsServer(t)
	api(t, srv, http.MethodPost, "/api/projects", `{"dir":"/home/dev/thing"}`)
	b.mu.Lock()
	b.openRun = "PRJ-1"
	b.mu.Unlock()

	res := api(t, srv, http.MethodDelete, "/api/projects/PRJ-1", "")
	if res.StatusCode != http.StatusConflict || !strings.Contains(readBody(t, res), "open run") {
		t.Fatalf("with an open run = %d, want 409 saying why", res.StatusCode)
	}

	b.mu.Lock()
	b.openRun = ""
	b.mu.Unlock()
	if res := api(t, srv, http.MethodDelete, "/api/projects/PRJ-1", ""); res.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", res.StatusCode)
	}
	if res := api(t, srv, http.MethodDelete, "/api/projects/PRJ-1", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("a second delete = %d, want 404", res.StatusCode)
	}
}

func TestProjectReposAreAnArrayAndAnUnknownProjectIs404(t *testing.T) {
	srv, _ := newProjectsServer(t)
	api(t, srv, http.MethodPost, "/api/projects", `{"dir":"/home/dev/thing"}`)
	repos := decode[[]Repository](t, api(t, srv, http.MethodGet, "/api/projects/PRJ-1/repos", ""))
	if len(repos) != 1 || repos[0].Name != "api" || repos[0].Main != "main" {
		t.Errorf("repos = %+v", repos)
	}
	if res := api(t, srv, http.MethodGet, "/api/projects/PRJ-9/repos", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("an unknown project = %d, want 404", res.StatusCode)
	}
}

func TestDirsCarryThePathAndARefusalIs400(t *testing.T) {
	srv, _ := newProjectsServer(t)
	got := decode[DirListing](t, api(t, srv, http.MethodGet, "/api/fs?path=src", ""))
	if got.Root != "/home/dev" || got.Path != "src" || len(got.Dirs) != 1 || !got.Dirs[0].Git {
		t.Errorf("listing = %+v", got)
	}
	res := api(t, srv, http.MethodGet, "/api/fs?path=../out", "")
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(readBody(t, res), "outside the root") {
		t.Errorf("a path outside the root = %d, want 400 with the sentence", res.StatusCode)
	}
}

func TestTheProjectRoutesRefuseOtherMethodsAndNeedTheFeature(t *testing.T) {
	srv, _ := newProjectsServer(t)
	for path, method := range map[string]string{
		"/api/fs":                   http.MethodPost,
		"/api/projects":             http.MethodPut,
		"/api/projects/PRJ-1":       http.MethodGet,
		"/api/projects/PRJ-1/repos": http.MethodPost,
	} {
		if res := api(t, srv, method, path, ""); res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", method, path, res.StatusCode)
		}
	}
	plain := newTestServer(t, Config{})
	if res := api(t, plain, http.MethodGet, "/api/projects", ""); res.StatusCode != http.StatusNotImplemented {
		t.Errorf("a backend without the seam = %d, want 501", res.StatusCode)
	}
}

func TestTheSkillsAndCommandsRoutesCarryTheProject(t *testing.T) {
	srv, b := newProjectsServer(t)
	api(t, srv, http.MethodGet, "/api/skills?project=PRJ-1", "")
	api(t, srv, http.MethodGet, "/api/skills/review?project=PRJ-1", "")
	api(t, srv, http.MethodPost, "/api/skills/trust", `{"project":"PRJ-1"}`)
	api(t, srv, http.MethodPost, "/api/skills/trust", `{}`)
	api(t, srv, http.MethodGet, "/api/commands?project=PRJ-1", "")
	api(t, srv, http.MethodGet, "/api/commands", "")
	want := []string{
		"skills:PRJ-1", "skill:PRJ-1:review", "trust:PRJ-1", "trust:", "commands:PRJ-1", "commands:",
	}
	b.mu.Lock()
	got := append([]string(nil), b.askedFor...)
	b.mu.Unlock()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("the seam was asked %v, want %v", got, want)
	}
}

func TestOpeningARunCarriesItsProject(t *testing.T) {
	srv := newTestServer(t, Config{})
	res := api(t, srv, http.MethodPost, "/api/runs", `{"projectId":"PRJ-1"}`)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d: %s", res.StatusCode, readBody(t, res))
	}
	if run := decode[Run](t, res); run.ProjectID != "PRJ-1" {
		t.Errorf("projectId = %q, want PRJ-1 echoed on the record", run.ProjectID)
	}
}

func (b *projectsBackend) UpdateProject(_ context.Context, id string, req ProjectPatch) (
	Project, error,
) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, p := range b.projects {
		if p.ID != id {
			continue
		}
		if req.Slots != nil {
			if *req.Slots < 0 || *req.Slots > 8 {
				return Project{}, Refuse(errors.New("slots must be between 0 and 8"))
			}
			b.projects[i].Slots = *req.Slots
		}
		if req.Paused != nil {
			b.projects[i].Paused = *req.Paused
		}
		if req.Name != nil {
			b.projects[i].Name = *req.Name
		}
		return b.projects[i], nil
	}
	return Project{}, ErrNoProject
}

func TestUpdatingAProjectAnswersForEachState(t *testing.T) {
	srv, _ := newProjectsServer(t)
	api(t, srv, http.MethodPost, "/api/projects", `{"dir":"/home/dev/thing"}`)

	res := api(t, srv, http.MethodPatch, "/api/projects/PRJ-1", `{"slots":2}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", res.StatusCode, readBody(t, res))
	}
	if got := decode[Project](t, res); got.Slots != 2 || got.Paused {
		t.Errorf("after slots = %+v", got)
	}
	res = api(t, srv, http.MethodPatch, "/api/projects/PRJ-1", `{"paused":true}`)
	if got := decode[Project](t, res); got.Slots != 2 || !got.Paused {
		t.Errorf("after pause = %+v, want the slots kept", got)
	}
	list := decode[[]Project](t, api(t, srv, http.MethodGet, "/api/projects", ""))
	if last := list[len(list)-1]; last.Slots != 2 || !last.Paused {
		t.Errorf("listed = %+v, want slots and paused", last)
	}

	res = api(t, srv, http.MethodPatch, "/api/projects/PRJ-1", `{"slots":9}`)
	if res.StatusCode != http.StatusBadRequest ||
		!strings.Contains(readBody(t, res), "slots must be between 0 and 8") {
		t.Errorf("slots 9 = %d, want 400 with the sentence", res.StatusCode)
	}
	if res := api(t, srv, http.MethodPatch, "/api/projects/PRJ-1", `{"color":"x"}`); res.StatusCode !=
		http.StatusBadRequest {
		t.Errorf("an unknown field = %d, want 400", res.StatusCode)
	}
	if res := api(t, srv, http.MethodPatch, "/api/projects/PRJ-9", `{"slots":1}`); res.StatusCode !=
		http.StatusNotFound {
		t.Errorf("an unknown project = %d, want 404", res.StatusCode)
	}
}

func (b *projectsBackend) ProjectTrust(_ context.Context, id string) (ProjectTrust, error) {
	b.asked("projecttrust:" + id)
	return ProjectTrust{
		Hooks: &HookTrust{Fingerprint: "h1", State: "pending"},
		MCP:   []MCPTrust{{Name: "srv", Transport: "stdio", Fingerprint: "m1", State: "pending"}},
	}, nil
}

func (b *projectsBackend) ApproveHooks(_ context.Context, id string, req TrustApproval) (TrustResult, error) {
	b.asked("hooks:" + id + ":" + req.Fingerprint)
	if req.Fingerprint == "stale" {
		return TrustResult{}, Refuse(errors.New("the definitions changed"))
	}
	return TrustResult{OpenRuns: 1}, nil
}

func (b *projectsBackend) ApproveMCP(_ context.Context, id, server string, req TrustApproval) (TrustResult, error) {
	b.asked("mcp:" + id + ":" + server + ":" + req.Fingerprint + ":" + req.Policy)
	return TrustResult{OpenRuns: 2}, nil
}

func (b *projectsBackend) PathGrants(_ context.Context, id string) ([]PathGrant, error) {
	b.asked("paths:" + id)
	return []PathGrant{{Root: ".", Dir: "/data"}}, nil
}

func (b *projectsBackend) ForgetPathGrants(_ context.Context, id string, req ForgetPaths) (int, error) {
	b.asked(fmt.Sprintf("forget:%s:%s:%s:%v", id, req.Root, req.Dir, req.All))
	return 3, nil
}

func TestRenamingAProjectReachesTheBackend(t *testing.T) {
	srv, _ := newProjectsServer(t)
	api(t, srv, http.MethodPost, "/api/projects", `{"dir":"/home/dev/thing"}`)
	res := api(t, srv, http.MethodPatch, "/api/projects/PRJ-1", `{"name":"X"}`)
	if got := decode[Project](t, res); got.Name != "X" {
		t.Errorf("renamed = %+v, want X", got)
	}
}

func TestTheTrustAndPathRoutesCarryTheirArguments(t *testing.T) {
	srv, b := newProjectsServer(t)
	tr := decode[ProjectTrust](t, api(t, srv, http.MethodGet, "/api/projects/PRJ-1/trust", ""))
	if tr.Hooks == nil || tr.Hooks.Fingerprint != "h1" || len(tr.MCP) != 1 || tr.MCP[0].Name != "srv" {
		t.Errorf("trust = %+v", tr)
	}
	res := api(t, srv, http.MethodPost, "/api/projects/PRJ-1/trust/hooks", `{"fingerprint":"h1"}`)
	if got := decode[TrustResult](t, res); got.OpenRuns != 1 {
		t.Errorf("hooks = %+v", got)
	}
	res = api(t, srv, http.MethodPost, "/api/projects/PRJ-1/trust/mcp/srv", `{"fingerprint":"m1","policy":"p1"}`)
	if got := decode[TrustResult](t, res); got.OpenRuns != 2 {
		t.Errorf("mcp = %+v", got)
	}
	grants := decode[[]PathGrant](t, api(t, srv, http.MethodGet, "/api/projects/PRJ-1/paths", ""))
	if len(grants) != 1 || grants[0].Root != "." || grants[0].Dir != "/data" {
		t.Errorf("grants = %+v", grants)
	}
	res = api(t, srv, http.MethodDelete, "/api/projects/PRJ-1/paths", `{"root":"sub","dir":"/data"}`)
	if got := decode[map[string]int](t, res); got["forgotten"] != 3 {
		t.Errorf("forget = %+v", got)
	}
	api(t, srv, http.MethodDelete, "/api/projects/PRJ-1/paths", `{"all":true}`)
	want := []string{
		"projecttrust:PRJ-1", "hooks:PRJ-1:h1", "mcp:PRJ-1:srv:m1:p1", "paths:PRJ-1",
		"forget:PRJ-1:sub:/data:false", "forget:PRJ-1:::true",
	}
	b.mu.Lock()
	got := append([]string(nil), b.askedFor...)
	b.mu.Unlock()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("the seam was asked %v, want %v", got, want)
	}
}

func TestTheTrustAndPathRoutesRefuseBadRequests(t *testing.T) {
	srv, b := newProjectsServer(t)
	for _, c := range []struct{ method, path, body, want string }{
		{http.MethodPost, "/api/projects/PRJ-1/trust/hooks", `{}`, "fingerprint is required"},
		{http.MethodPost, "/api/projects/PRJ-1/trust/mcp/srv", `{"policy":"p"}`, "fingerprint is required"},
		{http.MethodPost, "/api/projects/PRJ-1/trust/hooks", `{"fingerprint":"stale"}`, "the definitions changed"},
		{http.MethodDelete, "/api/projects/PRJ-1/paths", `{"root":"."}`, "dir or all is required"},
	} {
		res := api(t, srv, c.method, c.path, c.body)
		if body := readBody(t, res); res.StatusCode != http.StatusBadRequest || !strings.Contains(body, c.want) {
			t.Errorf("%s %s %s = %d %q, want 400 with %q", c.method, c.path, c.body, res.StatusCode, body, c.want)
		}
	}
	b.mu.Lock()
	got := append([]string(nil), b.askedFor...)
	b.mu.Unlock()
	if strings.Join(got, " ") != "hooks:PRJ-1:stale" {
		t.Errorf("the seam was asked %v, want only the stale approval", got)
	}
}
