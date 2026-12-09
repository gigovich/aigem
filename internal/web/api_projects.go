package web

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// The projects API: the registry a page lists, the one it adds to, the
// repositories a project holds, and the directories under the daemon's root a
// new project is picked from.

type ProjectsBackend interface {
	// Projects lists the registry in the order projects were added.
	Projects(ctx context.Context) ([]Project, error)
	// AddProject registers a directory under the daemon's root; a refusal is a *Refusal.
	AddProject(ctx context.Context, req NewProject) (Project, error)
	// RemoveProject forgets a project. ErrNoProject for an unknown id, a
	// Conflict while it has an open run. It never removes files.
	RemoveProject(ctx context.Context, id string) error
	// UpdateProject renames a project and sets the dispatcher's slots, pause and shell. ErrNoProject
	// for an unknown id, a *Refusal for slots out of range.
	UpdateProject(ctx context.Context, id string, req ProjectPatch) (Project, error)
	// ProjectRepos discovers the project's git checkouts on demand.
	ProjectRepos(ctx context.Context, id string) ([]Repository, error)
	// Dirs lists the sub-directories of path, relative to the daemon's root; a
	// path outside the root is a *Refusal.
	Dirs(ctx context.Context, path string) (DirListing, error)
	// ProjectTrust reads the project's hook and MCP server definitions and their approval state.
	ProjectTrust(ctx context.Context, id string) (ProjectTrust, error)
	// ApproveHooks and ApproveMCP approve what the page showed; a *Refusal when it changed since.
	ApproveHooks(ctx context.Context, id string, req TrustApproval) (TrustResult, error)
	ApproveMCP(ctx context.Context, id, server string, req TrustApproval) (TrustResult, error)
	// PathGrants lists the outside directories granted from the project or any directory in it.
	PathGrants(ctx context.Context, id string) ([]PathGrant, error)
	ForgetPathGrants(ctx context.Context, id string, req ForgetPaths) (int, error)
}

type ProjectTrust struct {
	Hooks *HookTrust `json:"hooks,omitempty"`
	MCP   []MCPTrust `json:"mcp"`
}

type HookTrust struct {
	Hooks       map[string][]HookMatcher `json:"hooks"`
	Disabled    bool                     `json:"disabled"`
	Fingerprint string                   `json:"fingerprint"`
	State       string                   `json:"state"`
}

type HookMatcher struct {
	Matcher string    `json:"matcher"`
	Hooks   []HookDef `json:"hooks"`
}

type HookDef struct {
	Type    string   `json:"type"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Shell   string   `json:"shell"`
	Timeout int      `json:"timeout"`
}

type MCPTrust struct {
	Name              string            `json:"name"`
	Transport         string            `json:"transport"`
	Command           string            `json:"command"`
	Args              []string          `json:"args"`
	Env               map[string]string `json:"env"`
	URL               string            `json:"url"`
	Headers           map[string]string `json:"headers"`
	OAuth             bool              `json:"oauth"`
	Disabled          bool              `json:"disabled"`
	AutoApprove       []string          `json:"autoApprove"`
	Fingerprint       string            `json:"fingerprint"`
	State             string            `json:"state"`
	PolicyFingerprint string            `json:"policyFingerprint"`
	PolicyState       string            `json:"policyState"`
}

type TrustApproval struct {
	Fingerprint string `json:"fingerprint"`
	Policy      string `json:"policy,omitempty"`
}

type TrustResult struct {
	OpenRuns int `json:"openRuns"`
}

type PathGrant struct {
	// Root is the directory the grant was made from, relative to the project; "." for the project itself.
	Root      string    `json:"root"`
	Dir       string    `json:"dir"`
	GrantedAt time.Time `json:"grantedAt"`
}

type ForgetPaths struct {
	Root string `json:"root"`
	Dir  string `json:"dir"`
	All  bool   `json:"all"`
}

type DirListing struct {
	Root string `json:"root"`
	Path string `json:"path"`
	Dirs []Dir  `json:"dirs"`
	// Truncated is set when the directory held more than the listing carries.
	Truncated bool `json:"truncated,omitempty"`
}

type Dir struct {
	Name string `json:"name"`
	Git  bool   `json:"git,omitempty"`
}

type Project struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Dir     string    `json:"dir"`
	Created time.Time `json:"created,omitzero"`
	// LoadError is why the project's environment could not be loaded, when it
	// could not. Runs cannot open in it until a load succeeds.
	LoadError string `json:"loadError,omitempty"`
	// Slots is how many tickets the dispatcher keeps running; 0 is off.
	Slots  int  `json:"slots"`
	Paused bool `json:"paused"`
	// Shell gives the project's ticket runs bash; ShellForced is set when the daemon gives it to
	// every project, whatever Shell says.
	Shell       bool `json:"shell"`
	ShellForced bool `json:"shellForced,omitempty"`
}

type ProjectPatch struct {
	Name   *string `json:"name,omitempty"`
	Slots  *int    `json:"slots,omitempty"`
	Paused *bool   `json:"paused,omitempty"`
	Shell  *bool   `json:"shell,omitempty"`
}

type NewProject struct {
	Dir  string `json:"dir"`
	Name string `json:"name,omitempty"`
	// GitInit makes a directory that is not a repository one, as tickets need.
	GitInit bool `json:"gitInit,omitempty"`
}

type Repository struct {
	// Name is the directory under the project, or empty for the project
	// directory itself.
	Name string `json:"name"`
	Dir  string `json:"dir"`
	// Main is the branch a run merges into: main or master, empty when the
	// checkout has neither.
	Main string `json:"main,omitempty"`
}

// ErrNoProject is returned for an id no project answers to.
var ErrNoProject = errors.New("web: no such project")

// ErrConflict is returned for an operation the current state refuses -
// forgetting a project while it has an open run, or pausing, resuming or
// deleting a run that is not in the state the operation needs. Conflict wraps
// it with the sentence a person reads, the way Busy does for ErrBusy.
var ErrConflict = errors.New("web: the operation conflicts with the current state")

func Conflict(reason string) error { return &conflict{reason: reason} }

type conflict struct{ reason string }

func (c *conflict) Error() string { return c.reason }
func (c *conflict) Unwrap() error { return ErrConflict }

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[ProjectsBackend](s, w, "projects")
	if !ok {
		return
	}
	items, err := b.Projects(r.Context())
	if err != nil {
		writeRunError(w, "listing projects", err)
		return
	}
	if items == nil {
		items = []Project{}
	}
	writeJSON(w, items)
}

func (s *Server) handleAddProject(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[ProjectsBackend](s, w, "projects")
	if !ok {
		return
	}
	var req NewProject
	if err := decodeJSON(w, r, &req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Dir == "" {
		http.Error(w, "dir is required", http.StatusBadRequest)
		return
	}
	p, err := b.AddProject(r.Context(), req)
	if err != nil {
		writeRunError(w, "adding a project", err)
		return
	}
	writeJSONStatus(w, http.StatusCreated, p)
}

func (s *Server) handleRemoveProject(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[ProjectsBackend](s, w, "projects")
	if !ok {
		return
	}
	if err := b.RemoveProject(r.Context(), r.PathValue("id")); err != nil {
		writeRunError(w, "removing a project", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[ProjectsBackend](s, w, "projects")
	if !ok {
		return
	}
	var req ProjectPatch
	if err := decodeJSON(w, r, &req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	p, err := b.UpdateProject(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeRunError(w, "changing a project", err)
		return
	}
	writeJSON(w, p)
}

func (s *Server) handleProjectRepos(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[ProjectsBackend](s, w, "projects")
	if !ok {
		return
	}
	repos, err := b.ProjectRepos(r.Context(), r.PathValue("id"))
	if err != nil {
		writeRunError(w, "listing a project's repositories", err)
		return
	}
	if repos == nil {
		repos = []Repository{}
	}
	writeJSON(w, repos)
}

func (s *Server) handleDirs(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[ProjectsBackend](s, w, "projects")
	if !ok {
		return
	}
	out, err := b.Dirs(r.Context(), r.URL.Query().Get("path"))
	if err != nil {
		writeRunError(w, "listing directories", err)
		return
	}
	if out.Dirs == nil {
		out.Dirs = []Dir{}
	}
	writeJSON(w, out)
}

func (s *Server) handleProjectTrust(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[ProjectsBackend](s, w, "projects")
	if !ok {
		return
	}
	out, err := b.ProjectTrust(r.Context(), r.PathValue("id"))
	if err != nil {
		writeRunError(w, "reading a project's trust", err)
		return
	}
	if out.MCP == nil {
		out.MCP = []MCPTrust{}
	}
	writeJSON(w, out)
}

func (s *Server) handleApproveHooks(w http.ResponseWriter, r *http.Request) {
	s.approve(w, r, "approving a project's hooks", func(b ProjectsBackend, req TrustApproval) (TrustResult, error) {
		return b.ApproveHooks(r.Context(), r.PathValue("id"), req)
	})
}

func (s *Server) handleApproveMCP(w http.ResponseWriter, r *http.Request) {
	s.approve(w, r, "approving a project's MCP server", func(b ProjectsBackend, req TrustApproval) (
		TrustResult, error,
	) {
		return b.ApproveMCP(r.Context(), r.PathValue("id"), r.PathValue("server"), req)
	})
}

func (s *Server) approve(w http.ResponseWriter, r *http.Request, doing string,
	call func(ProjectsBackend, TrustApproval) (TrustResult, error),
) {
	b, ok := backendOf[ProjectsBackend](s, w, "projects")
	if !ok {
		return
	}
	var req TrustApproval
	if err := decodeJSON(w, r, &req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Fingerprint == "" {
		http.Error(w, "fingerprint is required", http.StatusBadRequest)
		return
	}
	out, err := call(b, req)
	if err != nil {
		writeRunError(w, doing, err)
		return
	}
	writeJSON(w, out)
}

func (s *Server) handlePathGrants(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[ProjectsBackend](s, w, "projects")
	if !ok {
		return
	}
	grants, err := b.PathGrants(r.Context(), r.PathValue("id"))
	if err != nil {
		writeRunError(w, "listing a project's path grants", err)
		return
	}
	if grants == nil {
		grants = []PathGrant{}
	}
	writeJSON(w, grants)
}

func (s *Server) handleForgetPathGrants(w http.ResponseWriter, r *http.Request) {
	b, ok := backendOf[ProjectsBackend](s, w, "projects")
	if !ok {
		return
	}
	var req ForgetPaths
	if err := decodeJSON(w, r, &req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Dir == "" && !req.All {
		http.Error(w, "dir or all is required", http.StatusBadRequest)
		return
	}
	n, err := b.ForgetPathGrants(r.Context(), r.PathValue("id"), req)
	if err != nil {
		writeRunError(w, "forgetting a project's path grants", err)
		return
	}
	writeJSON(w, map[string]int{"forgotten": n})
}
