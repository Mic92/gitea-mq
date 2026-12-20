// It is not a faithful simulator: only the endpoints gitea-mq calls are
// implemented, with just enough state to drive the adapter and integration
// tests deterministically without network access.
package ghfake

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gh "github.com/google/go-github/v84/github"
)

type Installation struct {
	ID    int64
	Repos []string // owner/name
}

type PR struct {
	Number    int64
	Title     string
	State     string // open, closed
	Merged    bool
	User      string
	HeadRef   string
	HeadSHA   string
	BaseRef   string
	NodeID    string
	AutoMerge bool
	HTMLURL   string
	Labels    []string
	Draft     bool

	// MergeableState feeds REST mergeable_state; Mergeable (GraphQL enum,
	// default MERGEABLE), ReviewDecision and the thread counts feed the
	// pullRequest GraphQL query.
	MergeableState    string
	Mergeable         string
	ReviewDecision    string
	ResolvedThreads   int
	UnresolvedThreads int
}

type CheckRun struct {
	ID         int64
	Name       string
	HeadSHA    string
	Status     string
	Conclusion string
	DetailsURL string
	Output     struct{ Title, Summary string }
}

type Ruleset struct {
	ID           int64           `json:"id"`
	Name         string          `json:"name"`
	Target       string          `json:"target"`
	SourceType   string          `json:"source_type"`
	Enforcement  string          `json:"enforcement"`
	BypassActors []BypassActor   `json:"bypass_actors"`
	Conditions   json.RawMessage `json:"conditions,omitempty"`
	Rules        []RulesetRule   `json:"rules"`
}

type BypassActor struct {
	ActorID    int64  `json:"actor_id"`
	ActorType  string `json:"actor_type"`
	BypassMode string `json:"bypass_mode"`
}

type RulesetRule struct {
	Type       string          `json:"type"`
	Parameters json.RawMessage `json:"parameters,omitempty"`
}

type Repo struct {
	Owner, Name   string
	DefaultBranch string

	PRs  map[int64]*PR
	Refs map[string]string // branch -> sha
	// Parents[sha] lists a commit's parent SHAs. hMerge records the merge
	// commit's parents here so hUpdateRef can do a real ancestry walk for
	// its fast-forward check.
	Parents   map[string][]string
	CheckRuns map[string][]*CheckRun
	Rulesets  []*Ruleset
	// BehindBy["base...head"] feeds GET /compare/{base}...{head}.behind_by.
	// Missing entries default to 0 (head up to date with base).
	BehindBy map[string]int
	// ConflictOn[head] makes POST /merges with that head return 409.
	ConflictOn      map[string]bool
	Labels          map[string]bool
	LabelCreates    int
	LabelsForbidden bool
	// Settings tracks PATCH /repos/{o}/{r} keys.
	Settings map[string]any

	// ProtectedRefs[branch]=true makes a non-force PATCH on that ref return
	// 422 with GitHub's actual ruleset rejection message.
	ProtectedRefs map[string]bool

	// RequiredChecks[branch] feeds /rules/branches/{b} as a synthetic
	// required_status_checks rule, decoupled from Rulesets so tests can
	// stub rule evaluation directly.
	RequiredChecks map[string][]string

	// ThreadResolution[branch] adds a pull_request rule requiring review
	// threads resolved to /rules/branches/{b}.
	ThreadResolution map[string]bool

	// ProtectionChecks[branch] feeds classic branch protection; absent
	// branches answer 404 like unprotected ones.
	ProtectionChecks map[string][]string

	// Stacks feeds GET /stacks; nil answers 404 (feature disabled).
	Stacks []Stack
	// AsyncMerges records PUT /pulls/{n}/merge-async calls.
	AsyncMerges []int64
	// AsyncMergeStatus is the reported status (default "pending").
	AsyncMergeStatus string
	// AsyncMergeConflict makes merge-async return 409 with the UUID
	// "uuid-in-flight".
	AsyncMergeConflict bool
	// AsyncUUIDs lists the UUIDs merge-async handed out; AsyncResultReads the
	// UUIDs GET merge-async/{uuid} was asked for.
	AsyncUUIDs       []string
	AsyncResultReads []string
	// AsyncMergeResult is the single status => message GET merge-async/{uuid}
	// reports; empty means pending.
	AsyncMergeResult map[string]string

	LabelEvents map[int64][]LabelEvent
	Permissions map[string]string
}

type LabelEvent struct {
	Actor, Label string
	Removed      bool
}

type Stack struct {
	BaseRef string
	PRs     []int64 // bottom→top, resolved against Repo.PRs
}

// HookConfig mirrors the App-level webhook config (PATCH /app/hook/config).
type HookConfig struct {
	URL         string `json:"url,omitempty"`
	Secret      string `json:"secret,omitempty"`
	ContentType string `json:"content_type,omitempty"`
}

type Server struct {
	*httptest.Server

	mu       sync.Mutex
	installs map[int64]*Installation
	repos    map[string]*Repo // owner/name
	hookCfg  HookConfig
	idSeq    atomic.Int64
}

func New() *Server {
	s := &Server{
		installs: map[int64]*Installation{},
		repos:    map[string]*Repo{},
	}
	mux := http.NewServeMux()
	s.routes(mux)
	s.Server = httptest.NewServer(mux)
	return s
}

func (s *Server) nextID() int64 { return s.idSeq.Add(1) }

func (s *Server) HookConfig() HookConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hookCfg
}

func (s *Server) hGetHookConfig(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	cfg := s.hookCfg
	s.mu.Unlock()
	writeJSON(w, 200, cfg)
}

func (s *Server) hUpdateHookConfig(w http.ResponseWriter, r *http.Request) {
	var in HookConfig
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	if in.URL != "" {
		s.hookCfg.URL = in.URL
	}
	if in.Secret != "" {
		s.hookCfg.Secret = in.Secret
	}
	if in.ContentType != "" {
		s.hookCfg.ContentType = in.ContentType
	}
	cfg := s.hookCfg
	s.mu.Unlock()
	writeJSON(w, 200, cfg)
}

func (s *Server) AddInstallation(id int64, fullNames ...string) *Installation {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst := &Installation{ID: id, Repos: append([]string(nil), fullNames...)}
	s.installs[id] = inst
	return inst
}

func (s *Server) AddRepo(owner, name string) *Repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := &Repo{
		Owner:            owner,
		Name:             name,
		DefaultBranch:    "main",
		PRs:              map[int64]*PR{},
		Refs:             map[string]string{"main": "sha-main"},
		Parents:          map[string][]string{},
		CheckRuns:        map[string][]*CheckRun{},
		BehindBy:         map[string]int{},
		ConflictOn:       map[string]bool{},
		ProtectedRefs:    map[string]bool{},
		Settings:         map[string]any{},
		Labels:           map[string]bool{},
		RequiredChecks:   map[string][]string{},
		ProtectionChecks: map[string][]string{},
	}
	s.repos[owner+"/"+name] = r
	return r
}

func (s *Server) AddPR(owner, name string, pr PR) *PR {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.repos[owner+"/"+name]
	if pr.State == "" {
		pr.State = "open"
	}
	if pr.NodeID == "" {
		pr.NodeID = fmt.Sprintf("PR_%s_%d", name, pr.Number)
	}
	if pr.HTMLURL == "" {
		pr.HTMLURL = fmt.Sprintf("https://github.com/%s/%s/pull/%d", owner, name, pr.Number)
	}
	cp := pr
	r.PRs[pr.Number] = &cp
	return r.PRs[pr.Number]
}

func (s *Server) Repo(owner, name string) *Repo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repos[owner+"/"+name]
}

func (s *Server) Client() *gh.Client {
	c, err := gh.NewClient(nil).WithEnterpriseURLs(s.URL, s.URL)
	if err != nil {
		panic(err)
	}
	return c
}

// --- HTTP ---

const apiV3 = "/api/v3"

func (s *Server) routes(mux *http.ServeMux) {
	// App / installation.
	mux.HandleFunc("GET "+apiV3+"/app/hook/config", s.hGetHookConfig)
	mux.HandleFunc("PATCH "+apiV3+"/app/hook/config", s.hUpdateHookConfig)
	mux.HandleFunc("GET "+apiV3+"/app/installations", s.hListInstalls)
	mux.HandleFunc("POST "+apiV3+"/app/installations/{id}/access_tokens", s.hAccessToken)
	mux.HandleFunc("GET "+apiV3+"/installation/repositories", s.hInstallRepos)

	// Repos.
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}", s.hGetRepo)
	mux.HandleFunc("PATCH "+apiV3+"/repos/{o}/{r}", s.hPatchRepo)

	// Pulls.
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/pulls", s.hListPRs)
	mux.HandleFunc("POST "+apiV3+"/repos/{o}/{r}/pulls", s.hCreatePR)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/pulls/{n}", s.hGetPR)
	mux.HandleFunc("PATCH "+apiV3+"/repos/{o}/{r}/pulls/{n}", s.hEditPR)

	// Issues (comments).
	mux.HandleFunc("POST "+apiV3+"/repos/{o}/{r}/issues/{n}/comments", s.hCreateComment)

	// Check runs.
	mux.HandleFunc("POST "+apiV3+"/repos/{o}/{r}/check-runs", s.hCreateCheckRun)
	mux.HandleFunc("PATCH "+apiV3+"/repos/{o}/{r}/check-runs/{id}", s.hUpdateCheckRun)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/commits/{sha}/check-runs", s.hListCheckRuns)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/commits/{sha}/statuses", s.hListStatuses)

	// Git refs / branches.
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/git/ref/{ref...}", s.hGetRef)
	mux.HandleFunc("POST "+apiV3+"/repos/{o}/{r}/git/refs", s.hCreateRef)
	mux.HandleFunc("PATCH "+apiV3+"/repos/{o}/{r}/git/refs/{ref...}", s.hUpdateRef)
	mux.HandleFunc("DELETE "+apiV3+"/repos/{o}/{r}/git/refs/{ref...}", s.hDeleteRef)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/branches", s.hListBranches)
	mux.HandleFunc("POST "+apiV3+"/repos/{o}/{r}/merges", s.hMerge)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/stacks", s.hListStacks)
	mux.HandleFunc("PUT "+apiV3+"/repos/{o}/{r}/pulls/{n}/merge-async", s.hMergeAsync)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/pulls/{n}/merge-async/{uuid}", s.hMergeAsyncResult)
	mux.HandleFunc("DELETE "+apiV3+"/repos/{o}/{r}/issues/{n}/labels/{l}", s.hRemoveLabel)
	mux.HandleFunc("POST "+apiV3+"/repos/{o}/{r}/issues/{n}/labels", s.hAddLabels)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/issues/{n}/events", s.hIssueEvents)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/collaborators/{u}/permission", s.hPermission)
	mux.HandleFunc("POST "+apiV3+"/repos/{o}/{r}/labels", s.hCreateLabel)
	mux.HandleFunc("DELETE "+apiV3+"/repos/{o}/{r}/labels/{l...}", s.hDeleteLabel)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/compare/{basehead...}", s.hCompare)

	// Rules / rulesets.
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/rules/branches/{b}", s.hRulesForBranch)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/branches/{b}/protection/required_status_checks", s.hProtectionChecks)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/rulesets", s.hListRulesets)
	mux.HandleFunc("POST "+apiV3+"/repos/{o}/{r}/rulesets", s.hCreateRuleset)
	mux.HandleFunc("GET "+apiV3+"/repos/{o}/{r}/rulesets/{id}", s.hGetRuleset)
	mux.HandleFunc("PUT "+apiV3+"/repos/{o}/{r}/rulesets/{id}", s.hUpdateRuleset)

	// GraphQL.
	mux.HandleFunc("POST /api/graphql", s.hGraphQL)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "ghfake: unhandled "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	})
}

func (s *Server) repo(r *http.Request) (*Repo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	repo, ok := s.repos[r.PathValue("o")+"/"+r.PathValue("r")]
	return repo, ok
}

// repoOr404 resolves the repo from the request path, replying 404 when the
// repo is unknown so handlers only need the ok check.
func (s *Server) repoOr404(w http.ResponseWriter, r *http.Request) (*Repo, bool) {
	rp, ok := s.repo(r)
	if !ok {
		http.NotFound(w, r)
	}
	return rp, ok
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// --- handlers: app ---

func (s *Server) hListInstalls(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	out := make([]map[string]any, 0, len(s.installs))
	for _, in := range s.installs {
		out = append(out, map[string]any{"id": in.ID, "app_id": 1})
	}
	s.mu.Unlock()
	writeJSON(w, 200, out)
}

func (s *Server) hAccessToken(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 201, map[string]any{
		"token":      "ghs_fake_" + r.PathValue("id"),
		"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
}

func (s *Server) hInstallRepos(w http.ResponseWriter, r *http.Request) {
	// The fake routes by token: ghs_fake_<installID>. This avoids replicating
	// JWT parsing while still letting tests verify per-installation scoping.
	auth := r.Header.Get("Authorization")
	var instID int64
	if i := strings.LastIndex(auth, "_"); i >= 0 {
		instID, _ = strconv.ParseInt(auth[i+1:], 10, 64)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	inst := s.installs[instID]
	repos := make([]map[string]any, 0)
	if inst != nil {
		for _, full := range inst.Repos {
			if rp := s.repos[full]; rp != nil {
				repos = append(repos, repoJSON(rp))
			}
		}
	}
	writeJSON(w, 200, map[string]any{"total_count": len(repos), "repositories": repos})
}

// --- handlers: repo ---

func repoJSON(r *Repo) map[string]any {
	return map[string]any{
		"id":             1,
		"name":           r.Name,
		"full_name":      r.Owner + "/" + r.Name,
		"owner":          map[string]any{"login": r.Owner},
		"default_branch": r.DefaultBranch,
		"html_url":       "https://github.com/" + r.Owner + "/" + r.Name,
	}
}

func (s *Server) hGetRepo(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	writeJSON(w, 200, repoJSON(rp))
}

func (s *Server) hPatchRepo(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	for k, v := range body {
		rp.Settings[k] = v
	}
	s.mu.Unlock()
	writeJSON(w, 200, repoJSON(rp))
}

// --- handlers: pulls ---

func prJSON(owner, name string, p *PR) map[string]any {
	var am any
	if p.AutoMerge {
		am = map[string]any{"enabled_by": map[string]any{"login": p.User}}
	}
	return map[string]any{
		"number":   p.Number,
		"node_id":  p.NodeID,
		"title":    p.Title,
		"state":    p.State,
		"merged":   p.Merged,
		"html_url": p.HTMLURL,
		"user":     map[string]any{"login": p.User},
		"head": map[string]any{
			"ref": p.HeadRef, "sha": p.HeadSHA,
			"repo": map[string]any{"full_name": owner + "/" + name},
		},
		"base":            map[string]any{"ref": p.BaseRef},
		"auto_merge":      am,
		"labels":          labelsJSON(p.Labels),
		"draft":           p.Draft,
		"mergeable_state": p.MergeableState,
	}
}

func labelsJSON(names []string) []map[string]any {
	out := []map[string]any{}
	for _, n := range names {
		out = append(out, map[string]any{"name": n})
	}
	return out
}

func (s *Server) hListPRs(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	state := r.URL.Query().Get("state")
	s.mu.Lock()
	out := make([]map[string]any, 0, len(rp.PRs))
	for _, p := range rp.PRs {
		if state != "" && state != "all" && p.State != state {
			continue
		}
		out = append(out, prJSON(rp.Owner, rp.Name, p))
	}
	s.mu.Unlock()
	writeJSON(w, 200, out)
}

func (s *Server) hGetPR(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	n, _ := strconv.ParseInt(r.PathValue("n"), 10, 64)
	s.mu.Lock()
	p := rp.PRs[n]
	s.mu.Unlock()
	if p == nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, 200, prJSON(rp.Owner, rp.Name, p))
}

func (s *Server) hEditPR(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	n, _ := strconv.ParseInt(r.PathValue("n"), 10, 64)
	var body struct {
		State string `json:"state"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	p := rp.PRs[n]
	if p == nil {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if body.State != "" {
		p.State = body.State
	}
	s.mu.Unlock()
	writeJSON(w, 200, prJSON(rp.Owner, rp.Name, p))
}

func (s *Server) hCreatePR(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	var body struct{ Title, Head, Base string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	n := int64(len(rp.PRs) + 1)
	p := &PR{
		Number: n, Title: body.Title, HeadRef: body.Head, BaseRef: body.Base, State: "open",
		HeadSHA: rp.Refs[body.Head], NodeID: fmt.Sprintf("PR_%s_%d", rp.Name, n),
	}
	rp.PRs[n] = p
	s.mu.Unlock()
	writeJSON(w, 201, prJSON(rp.Owner, rp.Name, p))
}

func (s *Server) hCreateComment(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.repoOr404(w, r); !ok {
		return
	}
	writeJSON(w, 201, map[string]any{"id": s.nextID()})
}

// --- handlers: check runs ---

func checkRunJSON(c *CheckRun) map[string]any {
	out := map[string]any{
		"id": c.ID, "name": c.Name, "head_sha": c.HeadSHA,
		"status": c.Status, "details_url": c.DetailsURL,
		"output": map[string]any{"title": c.Output.Title, "summary": c.Output.Summary},
	}
	if c.Conclusion != "" {
		out["conclusion"] = c.Conclusion
	}
	return out
}

func (s *Server) hCreateCheckRun(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	var body struct {
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		DetailsURL string `json:"details_url"`
		Output     struct{ Title, Summary string }
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	cr := &CheckRun{
		ID: s.nextID(), Name: body.Name, HeadSHA: body.HeadSHA,
		Status: body.Status, Conclusion: body.Conclusion, DetailsURL: body.DetailsURL,
		Output: body.Output,
	}
	s.mu.Lock()
	rp.CheckRuns[body.HeadSHA] = append(rp.CheckRuns[body.HeadSHA], cr)
	s.mu.Unlock()
	writeJSON(w, 201, checkRunJSON(cr))
}

func (s *Server) hUpdateCheckRun(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		DetailsURL string `json:"details_url"`
		Output     struct{ Title, Summary string }
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, runs := range rp.CheckRuns {
		for _, cr := range runs {
			if cr.ID != id {
				continue
			}
			if body.Status != "" {
				cr.Status = body.Status
			}
			if body.Conclusion != "" {
				cr.Conclusion = body.Conclusion
			}
			if body.DetailsURL != "" {
				cr.DetailsURL = body.DetailsURL
			}
			if body.Output.Title != "" || body.Output.Summary != "" {
				cr.Output = body.Output
			}
			writeJSON(w, 200, checkRunJSON(cr))
			return
		}
	}
	http.NotFound(w, r)
}

func (s *Server) hListCheckRuns(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	sha := r.PathValue("sha")
	nameFilter := r.URL.Query().Get("check_name")
	s.mu.Lock()
	var out []map[string]any
	for _, cr := range rp.CheckRuns[sha] {
		if nameFilter != "" && cr.Name != nameFilter {
			continue
		}
		out = append(out, checkRunJSON(cr))
	}
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"total_count": len(out), "check_runs": out})
}

func (s *Server) hListStatuses(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.repoOr404(w, r); !ok {
		return
	}
	writeJSON(w, 200, []any{})
}

// --- handlers: refs / merge ---

func (s *Server) hGetRef(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	branch := strings.TrimPrefix(r.PathValue("ref"), "heads/")
	s.mu.Lock()
	sha, ok := rp.Refs[branch]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, 200, map[string]any{"ref": "refs/" + r.PathValue("ref"), "object": map[string]any{"sha": sha, "type": "commit"}})
}

func (s *Server) hCreateRef(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	var body struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	branch := strings.TrimPrefix(body.Ref, "refs/heads/")
	s.mu.Lock()
	if _, exists := rp.Refs[branch]; exists {
		s.mu.Unlock()
		writeJSON(w, 422, map[string]any{"message": "Reference already exists"})
		return
	}
	// Git D/F conflict (foo blocks foo/bar) surfaces as the generic 422,
	// indistinguishable from a ruleset rejection.
	for existing := range rp.Refs {
		if strings.HasPrefix(branch, existing+"/") || strings.HasPrefix(existing, branch+"/") {
			s.mu.Unlock()
			writeJSON(w, 422, map[string]any{"message": "Reference update failed"})
			return
		}
	}
	rp.Refs[branch] = body.SHA
	s.mu.Unlock()
	writeJSON(w, 201, map[string]any{"ref": body.Ref, "object": map[string]any{"sha": body.SHA}})
}

func (s *Server) hUpdateRef(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	branch := strings.TrimPrefix(r.PathValue("ref"), "heads/")
	var body struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	old, exists := rp.Refs[branch]
	if !exists {
		s.mu.Unlock()
		writeJSON(w, 422, map[string]any{"message": "Reference does not exist"})
		return
	}
	if !body.Force {
		if rp.ProtectedRefs[branch] {
			s.mu.Unlock()
			writeJSON(w, 422, map[string]any{"message": "Repository rule violations found\n\nChanges must be made through a pull request.\n\n"})
			return
		}
		if !rp.isAncestor(old, body.SHA) {
			s.mu.Unlock()
			writeJSON(w, 422, map[string]any{"message": "Update is not a fast forward"})
			return
		}
	}
	rp.Refs[branch] = body.SHA
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"ref": "refs/heads/" + branch, "object": map[string]any{"sha": body.SHA}})
}

// isAncestor reports whether ancestor is reachable from sha via Parents.
// Callers must hold s.mu.
func (rp *Repo) isAncestor(ancestor, sha string) bool {
	if ancestor == sha {
		return true
	}
	for _, p := range rp.Parents[sha] {
		if rp.isAncestor(ancestor, p) {
			return true
		}
	}
	return false
}

func (s *Server) hDeleteRef(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	branch := strings.TrimPrefix(r.PathValue("ref"), "heads/")
	s.mu.Lock()
	_, exists := rp.Refs[branch]
	delete(rp.Refs, branch)
	s.mu.Unlock()
	if !exists {
		writeJSON(w, 422, map[string]any{"message": "Reference does not exist"})
		return
	}
	w.WriteHeader(204)
}

func (s *Server) hListBranches(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	out := make([]map[string]any, 0, len(rp.Refs))
	for b, sha := range rp.Refs {
		out = append(out, map[string]any{"name": b, "commit": map[string]any{"sha": sha}})
	}
	s.mu.Unlock()
	writeJSON(w, 200, out)
}

func (s *Server) hMerge(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	var body struct{ Base, Head, CommitMessage string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	defer s.mu.Unlock()
	if rp.ConflictOn[body.Head] {
		writeJSON(w, 409, map[string]any{"message": "Merge conflict"})
		return
	}
	if _, ok := rp.Refs[body.Base]; !ok {
		http.NotFound(w, r)
		return
	}
	// Encode the base SHA so tests can verify the merge used a fresh base.
	mergeSHA := fmt.Sprintf("merge(%s,%s)", rp.Refs[body.Base], body.Head)
	rp.Parents[mergeSHA] = []string{rp.Refs[body.Base], body.Head}
	rp.Refs[body.Base] = mergeSHA
	writeJSON(w, 201, map[string]any{"sha": mergeSHA})
}

func (s *Server) hListStacks(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rp.Stacks == nil {
		writeJSON(w, 404, map[string]any{"message": "Not Found"})
		return
	}
	prFilter, _ := strconv.ParseInt(r.URL.Query().Get("pull_request"), 10, 64)
	out := []map[string]any{}
	for _, st := range rp.Stacks {
		prs := []map[string]any{}
		matched := prFilter == 0
		for _, n := range st.PRs {
			if n == prFilter {
				matched = true
			}
			p := rp.PRs[n]
			var mergedAt any
			if p.Merged {
				mergedAt = "2024-01-01T00:00:00Z"
			}
			prs = append(prs, map[string]any{
				"number":    p.Number,
				"merged_at": mergedAt,
				"head":      map[string]any{"ref": p.HeadRef, "sha": p.HeadSHA},
			})
		}
		if matched {
			out = append(out, map[string]any{
				"base":          map[string]any{"ref": st.BaseRef},
				"pull_requests": prs,
			})
		}
	}
	writeJSON(w, 200, out)
}

func (s *Server) hMergeAsync(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	n, _ := strconv.ParseInt(r.PathValue("n"), 10, 64)
	s.mu.Lock()
	defer s.mu.Unlock()
	if rp.AsyncMergeConflict {
		writeJSON(w, 409, map[string]any{"status": "pending", "details": map[string]any{
			"message": "a merge request already exists", "uuid": "uuid-in-flight",
		}})
		return
	}
	rp.AsyncMerges = append(rp.AsyncMerges, n)
	uuid := fmt.Sprintf("uuid-%d-%d", n, len(rp.AsyncMerges))
	rp.AsyncUUIDs = append(rp.AsyncUUIDs, uuid)
	status := rp.AsyncMergeStatus
	if status == "" {
		status = "pending"
	}
	writeJSON(w, 202, map[string]any{"status": status, "details": map[string]any{"message": "boom", "uuid": uuid}})
}

func (s *Server) hMergeAsyncResult(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	uuid := r.PathValue("uuid")
	rp.AsyncResultReads = append(rp.AsyncResultReads, uuid)
	status, message := "pending", ""
	for st, msg := range rp.AsyncMergeResult {
		status, message = st, msg
	}
	writeJSON(w, 200, map[string]any{"status": status, "details": map[string]any{"message": message, "uuid": uuid}})
}

func (s *Server) hRemoveLabel(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	n, _ := strconv.ParseInt(r.PathValue("n"), 10, 64)
	label := r.PathValue("l")
	s.mu.Lock()
	defer s.mu.Unlock()
	p := rp.PRs[n]
	if p == nil {
		writeJSON(w, 404, map[string]any{"message": "Not Found"})
		return
	}
	for i, l := range p.Labels {
		if l == label {
			p.Labels = append(p.Labels[:i], p.Labels[i+1:]...)
			writeJSON(w, 200, []any{})
			return
		}
	}
	writeJSON(w, 404, map[string]any{"message": "Label does not exist"})
}

func (s *Server) hCreateLabel(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	defer s.mu.Unlock()
	if rp.LabelsForbidden {
		writeJSON(w, 403, map[string]any{"message": "Resource not accessible by integration"})
		return
	}
	if rp.Labels[body.Name] {
		writeJSON(w, 422, map[string]any{
			"message": "Validation Failed",
			"errors":  []map[string]any{{"resource": "Label", "code": "already_exists", "field": "name"}},
		})
		return
	}
	rp.Labels[body.Name] = true
	rp.LabelCreates++
	writeJSON(w, 201, map[string]any{"name": body.Name})
}

func (s *Server) hAddLabels(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	n, _ := strconv.ParseInt(r.PathValue("n"), 10, 64)
	// go-github sends a bare array; GitHub also accepts {"labels": [...]}.
	raw, _ := io.ReadAll(r.Body)
	var names []string
	if json.Unmarshal(raw, &names) != nil {
		var obj struct {
			Labels []string `json:"labels"`
		}
		_ = json.Unmarshal(raw, &obj)
		names = obj.Labels
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rp.LabelsForbidden {
		writeJSON(w, 403, map[string]any{"message": "Resource not accessible by integration"})
		return
	}
	p := rp.PRs[n]
	if p == nil {
		writeJSON(w, 404, map[string]any{"message": "Not Found"})
		return
	}
	for _, l := range names {
		rp.Labels[l] = true
		if !slices.Contains(p.Labels, l) {
			p.Labels = append(p.Labels, l)
		}
	}
	writeJSON(w, 200, labelsJSON(p.Labels))
}

func (s *Server) hDeleteLabel(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	label := r.PathValue("l")
	s.mu.Lock()
	defer s.mu.Unlock()
	if rp.LabelsForbidden {
		writeJSON(w, 403, map[string]any{"message": "Resource not accessible by integration"})
		return
	}
	if !rp.Labels[label] {
		writeJSON(w, 404, map[string]any{"message": "Not Found"})
		return
	}
	delete(rp.Labels, label)
	for _, p := range rp.PRs {
		p.Labels = slices.DeleteFunc(p.Labels, func(l string) bool { return l == label })
	}
	w.WriteHeader(204)
}

func (s *Server) hCompare(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	behind := rp.BehindBy[r.PathValue("basehead")]
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"behind_by": behind, "ahead_by": 0, "commits": []any{}})
}

// --- handlers: rules ---

func (s *Server) hProtectionChecks(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	b := r.PathValue("b")
	s.mu.Lock()
	checks, protected := rp.ProtectionChecks[b]
	s.mu.Unlock()
	if !protected {
		writeJSON(w, 404, map[string]any{"message": "Branch not protected"})
		return
	}
	writeJSON(w, 200, map[string]any{"strict": true, "contexts": checks})
}

func (s *Server) hRulesForBranch(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	b := r.PathValue("b")
	s.mu.Lock()
	checks := rp.RequiredChecks[b]
	threads := rp.ThreadResolution[b]
	s.mu.Unlock()
	rules := []any{}
	if len(checks) > 0 {
		var rc []map[string]any
		for _, c := range checks {
			rc = append(rc, map[string]any{"context": c})
		}
		rules = append(rules, map[string]any{
			"type": "required_status_checks",
			"parameters": map[string]any{
				"required_status_checks": rc,
			},
		})
	}
	if threads {
		rules = append(rules, map[string]any{
			"type":       "pull_request",
			"parameters": map[string]any{"required_review_thread_resolution": true},
		})
	}
	writeJSON(w, 200, rules)
}

func (s *Server) hListRulesets(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, 200, rp.Rulesets)
}

func (s *Server) hCreateRuleset(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	var rs Ruleset
	_ = json.NewDecoder(r.Body).Decode(&rs)
	rs.ID = s.nextID()
	if rs.SourceType == "" {
		rs.SourceType = "Repository"
	}
	s.mu.Lock()
	rp.Rulesets = append(rp.Rulesets, &rs)
	s.mu.Unlock()
	writeJSON(w, 201, rs)
}

func (s *Server) ruleset(rp *Repo, r *http.Request) *Ruleset {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	for _, rs := range rp.Rulesets {
		if rs.ID == id {
			return rs
		}
	}
	return nil
}

func (s *Server) hGetRuleset(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rs := s.ruleset(rp, r)
	if rs == nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, 200, rs)
}

// Org-sourced rulesets are visible on the repo but only editable at org level.
func (s *Server) hUpdateRuleset(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rs := s.ruleset(rp, r)
	if rs == nil || rs.SourceType != "Repository" {
		http.NotFound(w, r)
		return
	}
	id := rs.ID
	_ = json.NewDecoder(r.Body).Decode(rs)
	rs.ID = id
	writeJSON(w, 200, rs)
}

// --- GraphQL: disablePullRequestAutoMerge and the pullRequest merge state ---

// threadPage is the GraphQL page size of reviewThreads.
const threadPage = 100

func (s *Server) hGraphQL(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if strings.Contains(body.Query, "pullRequest(number:") {
		s.gqlPullRequest(w, body.Variables)
		return
	}
	if !strings.Contains(body.Query, "disablePullRequestAutoMerge") {
		writeJSON(w, 200, map[string]any{"errors": []any{map[string]any{"message": "ghfake: unsupported query"}}})
		return
	}
	nodeID, _ := body.Variables["id"].(string)
	s.mu.Lock()
	var found *PR
	for _, rp := range s.repos {
		for _, p := range rp.PRs {
			if p.NodeID == nodeID {
				found = p
			}
		}
	}
	// Match real GitHub: disabling when not enabled is a GraphQL error so the
	// adapter's tolerance path is exercised.
	if found == nil || !found.AutoMerge {
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"errors": []any{map[string]any{"message": "Pull request auto merge is not enabled."}}})
		return
	}
	found.AutoMerge = false
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"data": map[string]any{
		"disablePullRequestAutoMerge": map[string]any{"clientMutationId": nil},
	}})
}

// gqlPullRequest answers the merge-state query, paging review threads (resolved
// first) threadPage at a time with the offset as cursor.
func (s *Server) gqlPullRequest(w http.ResponseWriter, vars map[string]any) {
	owner, _ := vars["owner"].(string)
	name, _ := vars["name"].(string)
	number, _ := vars["number"].(float64)
	after := 0
	if c, ok := vars["after"].(string); ok && c != "" {
		after, _ = strconv.Atoi(c)
	}
	s.mu.Lock()
	var p *PR
	if rp := s.repos[owner+"/"+name]; rp != nil {
		p = rp.PRs[int64(number)]
	}
	if p == nil {
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"errors": []any{map[string]any{"message": "Could not resolve to a PullRequest"}}})
		return
	}
	total := p.ResolvedThreads + p.UnresolvedThreads
	end := min(after+threadPage, total)
	nodes := []any{}
	for i := after; i < end; i++ {
		nodes = append(nodes, map[string]any{"isResolved": i < p.ResolvedThreads})
	}
	mergeable := p.Mergeable
	if mergeable == "" {
		mergeable = "MERGEABLE"
	}
	var decision any
	if p.ReviewDecision != "" {
		decision = p.ReviewDecision
	}
	pr := map[string]any{
		"isDraft":        p.Draft,
		"mergeable":      mergeable,
		"reviewDecision": decision,
		"reviewThreads": map[string]any{
			"pageInfo": map[string]any{"hasNextPage": end < total, "endCursor": strconv.Itoa(end)},
			"nodes":    nodes,
		},
	}
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": pr}}})
}

func (s *Server) hIssueEvents(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	n, _ := strconv.ParseInt(r.PathValue("n"), 10, 64)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []any{}
	for _, e := range rp.LabelEvents[n] {
		event := "labeled"
		if e.Removed {
			event = "unlabeled"
		}
		out = append(out, map[string]any{
			"event": event,
			"actor": map[string]any{"login": e.Actor},
			"label": map[string]any{"name": e.Label},
		})
	}
	writeJSON(w, 200, out)
}

func (s *Server) hPermission(w http.ResponseWriter, r *http.Request) {
	rp, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	perm, ok := rp.Permissions[r.PathValue("u")]
	if !ok {
		writeJSON(w, 404, map[string]any{"message": "Not Found"})
		return
	}
	writeJSON(w, 200, map[string]any{"permission": perm})
}
