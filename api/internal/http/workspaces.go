package httpapi

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/apierr"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/auth"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/identity"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/routing"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/runtime"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/workspaceinput"
)

type WorkspaceHandler struct {
	store        *workspaceStore
	identity     *identity.Store
	managerURL   string
	token        string
	client       *http.Client
	operations   chan struct{}
	hub          *routing.Hub
	routes       *runtime.Store
	engine       *core.Engine
	idleTimeout  time.Duration
	activityMu   sync.Mutex
	idleStopping string
}

func newWorkspaceHandler(dataPath, managerURL, token string) (*WorkspaceHandler, error) {
	return newWorkspaceHandlerWithIdentity(dataPath, managerURL, token, nil, nil, nil, nil, 0)
}

func newWorkspaceHandlerWithIdentity(dataPath, managerURL, token string, id *identity.Store, hub *routing.Hub, routes *runtime.Store, engine *core.Engine, idleTimeout time.Duration) (*WorkspaceHandler, error) {
	store, err := openWorkspaceStore(dataPath)
	if err != nil {
		return nil, err
	}
	h := &WorkspaceHandler{
		store:      store,
		identity:   id,
		managerURL: strings.TrimRight(managerURL, "/"),
		token:      token,
		client: &http.Client{
			Timeout: 75 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		operations:  make(chan struct{}, 1),
		hub:         hub,
		routes:      routes,
		engine:      engine,
		idleTimeout: idleTimeout,
	}
	return h, nil
}

func (h *WorkspaceHandler) startIdleChecker(ctx context.Context) {
	if h.idleTimeout <= 0 {
		return
	}
	interval := min(5*time.Minute, max(time.Second, h.idleTimeout/4))
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := h.checkIdleWorkspaces(ctx, ""); err != nil && ctx.Err() == nil {
					slog.Warn("workspace idle check", "error", err)
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (h *WorkspaceHandler) checkIdleWorkspaces(ctx context.Context, projectID string) error {
	if h.idleTimeout <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var failures error
	for _, ws := range h.store.list() {
		if ctx.Err() != nil {
			return errors.Join(failures, ctx.Err())
		}
		if (projectID != "" && workspaceProjectID(ws) != projectID) || !h.isIdle(ws, time.Now()) {
			continue
		}
		select {
		case h.operations <- struct{}{}:
			err := h.stopIdleWorkspace(ctx, ws.ID)
			<-h.operations
			failures = errors.Join(failures, err)
		default:
			// An explicit lifecycle or Git operation owns the mutation slot.
		}
	}
	return failures
}

func (h *WorkspaceHandler) isIdle(ws Workspace, now time.Time) bool {
	if ws.Status == "stopped" && ws.LastStoppedAt != nil {
		return false
	}
	if ws.EditorLeaseUntil != nil && ws.EditorLeaseUntil.After(now) {
		return false
	}
	last := ws.UpdatedAt
	if last.IsZero() {
		last = ws.CreatedAt
	}
	if ws.LastActiveAt != nil && ws.LastActiveAt.After(last) {
		last = *ws.LastActiveAt
	}
	return now.Sub(last) >= h.idleTimeout
}

func (h *WorkspaceHandler) stopIdleWorkspace(ctx context.Context, id string) error {
	ws, exists := h.store.get(id)
	if !exists || !h.isIdle(ws, time.Now()) {
		return nil
	}
	// Old metadata did not persist the state. Ask the manager before stopping,
	// including when the prior coordinator lost the response to a stop.
	status := h.dockerStatus(ctx, ws)
	h.activityMu.Lock()
	ws, exists = h.store.get(id)
	if !exists || !h.isIdle(ws, time.Now()) {
		h.activityMu.Unlock()
		return nil
	}
	h.idleStopping = id
	h.activityMu.Unlock()
	defer func() {
		h.activityMu.Lock()
		h.idleStopping = ""
		h.activityMu.Unlock()
	}()
	switch status.Status {
	case "running", "starting", "error":
		if failure := h.manager(ctx, http.MethodPost, "/workspace/stop", map[string]string{"workspace_id": id}, nil); failure != nil {
			return failure
		}
	case "stopped":
	case "unavailable":
		return managerUnavailable()
	default:
		return nil
	}
	now := time.Now().UTC()
	ws.Status, ws.CodeServerURL, ws.ContainerID = "stopped", "", ""
	ws.UpdatedAt, ws.LastStoppedAt, ws.EditorLeaseUntil = now, &now, nil
	return h.store.put(id, &ws)
}

func (h *WorkspaceHandler) recordActivity(id string, editor bool) error {
	if h.idleTimeout <= 0 {
		return nil
	}
	h.activityMu.Lock()
	defer h.activityMu.Unlock()
	ws, exists := h.store.get(id)
	if !exists || h.idleStopping == id || (ws.Status == "stopped" && ws.LastStoppedAt != nil) {
		return nil
	}
	now := time.Now().UTC()
	if ws.LastActiveAt != nil && now.Sub(*ws.LastActiveAt) < min(5*time.Second, h.idleTimeout/4) &&
		(!editor || (ws.EditorLeaseUntil != nil && ws.EditorLeaseUntil.Sub(now) > 10*time.Second)) {
		return nil
	}
	ws.LastActiveAt = &now
	if editor {
		expiry := now.Add(15 * time.Second)
		ws.EditorLeaseUntil = &expiry
	}
	return h.store.put(id, &ws)
}

func validateWorkspaceCreate(input WorkspaceCreate) string {
	name := strings.TrimSpace(input.Name)
	switch {
	case name == "" || len(name) > 100 || strings.ContainsFunc(name, unicode.IsControl):
		return "name must be between 1 and 100 bytes without control characters"
	case !workspaceinput.ValidRepositoryURL(input.RepositoryURL):
		return "repository_url must be a GitHub HTTPS repository URL without credentials"
	case input.Branch != "" && !workspaceinput.ValidBranch(input.Branch):
		return "invalid branch name"
	default:
		return ""
	}
}

func workspaceProjectID(ws Workspace) string {
	if ws.ProjectID != "" {
		return ws.ProjectID
	}
	return identity.DefaultProject
}

func requestedProjectID(r *http.Request, bodyProject string) string {
	if bodyProject != "" {
		return bodyProject
	}
	if h := strings.TrimSpace(r.Header.Get("X-Kamui-Project")); h != "" {
		return h
	}
	if q := strings.TrimSpace(r.URL.Query().Get("project_id")); q != "" {
		return q
	}
	if p, ok := auth.FromContext(r.Context()); ok && p.ActiveProjectID != "" {
		return p.ActiveProjectID
	}
	return identity.DefaultProject
}

func (h *WorkspaceHandler) authorizeProject(w http.ResponseWriter, r *http.Request, projectID string, perm identity.Permission) (identity.Principal, bool) {
	if h.identity == nil {
		return auth.OperatorPrincipal(), true
	}
	p, ok := auth.FromContext(r.Context())
	if !ok {
		apierr.WriteError(w, http.StatusUnauthorized, "unauthorized", "unauthorized")
		return identity.Principal{}, false
	}
	if _, err := h.identity.Authorize(r.Context(), p, projectID, perm); err != nil {
		apierr.WriteError(w, http.StatusForbidden, "forbidden", "you do not have permission for this project operation")
		return identity.Principal{}, false
	}
	return p, true
}

func (h *WorkspaceHandler) userGitToken(ctx context.Context, p identity.Principal) string {
	if h.identity == nil || p.User.ID == "" {
		return ""
	}
	tok, err := h.identity.GetUserGitHubToken(ctx, p.User.ID)
	if err != nil {
		return ""
	}
	return tok
}

func (h *WorkspaceHandler) Create(w http.ResponseWriter, r *http.Request) {
	var input WorkspaceCreate
	if !readWorkspaceJSON(w, r, &input) {
		return
	}
	if message := validateWorkspaceCreate(input); message != "" {
		apierr.WriteError(w, http.StatusBadRequest, "bad_request", message)
		return
	}
	projectID := requestedProjectID(r, input.ProjectID)
	p, ok := h.authorizeProject(w, r, projectID, identity.PermWorkspaceWrite)
	if !ok {
		return
	}
	var workspace Workspace
	var err error
	if h.identity == nil {
		workspace, err = h.store.create(input)
	} else {
		workspace, err = h.store.createOwned(input, projectID, p.User.ID)
	}
	if err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, "storage_error", "could not save workspace metadata")
		return
	}
	if h.identity != nil {
		_ = h.identity.RecordAudit(r.Context(), p.User.ID, projectID, "workspace.create", "workspace", workspace.ID, "success", workspace.Name)
	}
	apierr.WriteJSON(w, http.StatusCreated, workspace)
}

func readWorkspaceJSON(w http.ResponseWriter, r *http.Request, input any) bool {
	if err := readJSON(w, r, 64*1024, input); err != nil {
		apierr.WriteError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return false
	}
	return true
}

type managerFailure struct {
	status int
	detail apierr.ErrorDetail
}

func (e *managerFailure) Error() string { return e.detail.Code + ": " + e.detail.Message }

func (e *managerFailure) write(w http.ResponseWriter) {
	apierr.WriteError(w, e.status, e.detail.Code, e.detail.Message)
}

func managerUnavailable() *managerFailure {
	return &managerFailure{http.StatusBadGateway, apierr.ErrorDetail{
		Code: "manager_unavailable", Message: "workspace manager is unavailable",
	}}
}

func (h *WorkspaceHandler) manager(ctx context.Context, method, path string, input, output any) *managerFailure {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return managerUnavailable()
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.managerURL+path, body)
	if err != nil {
		return managerUnavailable()
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := h.client.Do(req)
	if err != nil {
		return managerUnavailable()
	}
	defer resp.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 400 && resp.StatusCode < 600 && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		var failure apierr.ErrorResponse
		if err := decoder.Decode(&failure); err == nil && failure.Error.Code != "" && failure.Error.Message != "" {
			return &managerFailure{resp.StatusCode, failure.Error}
		}
		return managerUnavailable()
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return managerUnavailable()
	}
	if output != nil && decoder.Decode(output) != nil {
		return managerUnavailable()
	}
	return nil
}

func (h *WorkspaceHandler) dockerStatus(ctx context.Context, workspace Workspace) Workspace {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	workspace.Status, workspace.ContainerID, workspace.CodeServerURL = "unavailable", "", ""
	var status struct {
		Status      string `json:"status"`
		ContainerID string `json:"container_id"`
	}
	if failure := h.manager(ctx, http.MethodGet, "/workspace/status?id="+url.QueryEscape(workspace.ID), nil, &status); failure != nil {
		return workspace
	}
	switch status.Status {
	case "running", "stopped", "starting", "stopping", "creating", "error":
		workspace.Status = status.Status
		workspace.ContainerID = status.ContainerID
		if status.Status == "running" {
			workspace.CodeServerURL = "/workspace/" + workspace.ID + "/"
		}
	}
	return workspace
}

func (h *WorkspaceHandler) List(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()

	allowed := map[string]bool{}
	explicitProject := strings.TrimSpace(r.Header.Get("X-Kamui-Project"))
	if explicitProject == "" {
		explicitProject = strings.TrimSpace(r.URL.Query().Get("project_id"))
	}
	if h.identity != nil {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			apierr.WriteError(w, http.StatusUnauthorized, "unauthorized", "unauthorized")
			return
		}
		if explicitProject != "" {
			if _, ok := h.authorizeProject(w, r, explicitProject, identity.PermWorkspaceRead); !ok {
				return
			}
			allowed[explicitProject] = true
		} else {
			ids, err := h.identity.UserProjectIDs(r.Context(), p.User.ID)
			if err != nil {
				apierr.WriteError(w, http.StatusInternalServerError, "storage_error", "could not load project memberships")
				return
			}
			for _, id := range ids {
				allowed[id] = true
			}
		}
	}

	all := h.store.list()
	workspaces := make([]Workspace, 0, len(all))
	for _, ws := range all {
		if h.identity != nil && !allowed[workspaceProjectID(ws)] {
			continue
		}
		workspaces = append(workspaces, h.dockerStatus(ctx, ws))
	}
	apierr.WriteJSON(w, http.StatusOK, workspaces)
}

func (h *WorkspaceHandler) workspace(w http.ResponseWriter, r *http.Request, perm identity.Permission) (Workspace, identity.Principal, bool) {
	workspace, ok := h.store.get(r.PathValue("id"))
	if !ok {
		apierr.WriteError(w, http.StatusNotFound, "not_found", "workspace not found")
		return Workspace{}, identity.Principal{}, false
	}
	p, ok := h.authorizeProject(w, r, workspaceProjectID(workspace), perm)
	if !ok {
		return Workspace{}, identity.Principal{}, false
	}
	return workspace, p, true
}

func (h *WorkspaceHandler) Get(w http.ResponseWriter, r *http.Request) {
	if workspace, _, ok := h.workspace(w, r, identity.PermWorkspaceRead); ok {
		apierr.WriteJSON(w, http.StatusOK, h.dockerStatus(r.Context(), workspace))
	}
}

func (h *WorkspaceHandler) Start(w http.ResponseWriter, r *http.Request) {
	h.lifecycle(w, r, "start")
}

func (h *WorkspaceHandler) Stop(w http.ResponseWriter, r *http.Request) {
	h.lifecycle(w, r, "stop")
}

func (h *WorkspaceHandler) Restart(w http.ResponseWriter, r *http.Request) {
	h.lifecycle(w, r, "restart")
}

func (h *WorkspaceHandler) Delete(w http.ResponseWriter, r *http.Request) {
	h.lifecycle(w, r, "delete")
}

func (h *WorkspaceHandler) acquire(w http.ResponseWriter, r *http.Request) bool {
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case h.operations <- struct{}{}:
		return true
	case <-r.Context().Done():
		return false
	case <-timer.C:
		apierr.WriteError(w, http.StatusConflict, "workspace_busy", "a workspace operation is already in progress")
		return false
	}
}

// Logs streams the bounded workspace container log tail through the manager.
func (h *WorkspaceHandler) Logs(w http.ResponseWriter, r *http.Request) {
	workspace, _, ok := h.workspace(w, r, identity.PermWorkspaceRead)
	if !ok {
		return
	}
	var result struct {
		Tail string `json:"tail"`
	}
	if failure := h.manager(r.Context(), "GET", "/workspace/logs?id="+url.QueryEscape(workspace.ID), nil, &result); failure != nil {
		failure.write(w)
		return
	}
	apierr.WriteJSON(w, http.StatusOK, result)
}

func (h *WorkspaceHandler) lifecycle(w http.ResponseWriter, r *http.Request, operation string) {
	if !h.acquire(w, r) {
		return
	}
	defer func() { <-h.operations }()

	workspace, principal, ok := h.workspace(w, r, identity.PermWorkspaceWrite)
	if !ok {
		return
	}
	ctx := r.Context()
	id := map[string]string{"workspace_id": workspace.ID}
	if operation == "restart" {
		if failure := h.manager(ctx, http.MethodPost, "/workspace/stop", id, nil); failure != nil {
			failure.write(w)
			return
		}
		operation = "start"
	}
	input := any(id)
	if operation == "start" {
		if err := h.persistLifecycle(workspace.ID, "starting"); err != nil {
			apierr.WriteError(w, http.StatusInternalServerError, "storage_error", "could not record workspace startup")
			return
		}
		payload := map[string]string{
			"id": workspace.ID, "name": workspace.Name,
			"repository_url": workspace.RepositoryURL, "branch": workspace.Branch,
		}
		if gitToken := h.userGitToken(ctx, principal); gitToken != "" {
			payload["git_token"] = gitToken
		}
		input = payload
	}
	if failure := h.manager(ctx, http.MethodPost, "/workspace/"+operation, input, nil); failure != nil {
		failure.write(w)
		return
	}
	if operation == "delete" {
		h.activityMu.Lock()
		defer h.activityMu.Unlock()
		if err := h.store.put(workspace.ID, nil); err != nil {
			apierr.WriteError(w, http.StatusInternalServerError, "storage_error", "container was removed but workspace metadata could not be removed")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	workspace = h.dockerStatus(ctx, workspace)
	state := workspace.Status
	if operation == "stop" {
		state = "stopped"
	} else if state != "running" {
		state = "starting"
	}
	if err := h.persistLifecycle(workspace.ID, state); err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, "storage_error", "workspace operation completed but metadata could not be saved")
		return
	}
	saved, _ := h.store.get(workspace.ID)
	workspace.UpdatedAt, workspace.LastActiveAt, workspace.LastStoppedAt = saved.UpdatedAt, saved.LastActiveAt, saved.LastStoppedAt
	apierr.WriteJSON(w, http.StatusOK, workspace)
}

func (h *WorkspaceHandler) persistLifecycle(id, state string) error {
	h.activityMu.Lock()
	defer h.activityMu.Unlock()
	workspace, exists := h.store.get(id)
	if !exists {
		return errors.New("workspace metadata missing")
	}
	now := time.Now().UTC()
	workspace.Status, workspace.UpdatedAt = state, now
	if state == "stopped" {
		workspace.LastStoppedAt = &now
		workspace.EditorLeaseUntil = nil
	} else {
		workspace.LastStoppedAt = nil
		workspace.LastActiveAt = &now
	}
	return h.store.put(id, &workspace)
}

type GitStatus struct {
	Branch    string   `json:"branch"`
	Ahead     int      `json:"ahead"`
	Behind    int      `json:"behind"`
	Staged    []string `json:"staged"`
	Unstaged  []string `json:"unstaged"`
	Untracked []string `json:"untracked"`
}

type gitCommand struct {
	WorkspaceID string   `json:"workspace_id"`
	Command     string   `json:"command"`
	Args        []string `json:"args,omitempty"`
	GitToken    string   `json:"git_token,omitempty"`
}

func (h *WorkspaceHandler) git(w http.ResponseWriter, r *http.Request, command string, args []string, result any) bool {
	if !h.acquire(w, r) {
		return false
	}
	defer func() { <-h.operations }()

	perm := identity.PermWorkspaceWrite
	if command == "status" {
		perm = identity.PermWorkspaceRead
	}
	workspace, principal, ok := h.workspace(w, r, perm)
	if !ok {
		return false
	}
	input := gitCommand{WorkspaceID: workspace.ID, Command: command, Args: args}
	if command == "push" || command == "pull" {
		input.GitToken = h.userGitToken(r.Context(), principal)
	}
	if failure := h.manager(r.Context(), http.MethodPost, "/workspace/git", input, result); failure != nil {
		failure.write(w)
		return false
	}
	if err := h.recordActivity(workspace.ID, false); err != nil {
		slog.Warn("record workspace Git activity", "workspace", workspace.ID, "error", err)
	}
	return true
}

func (h *WorkspaceHandler) GitStatus(w http.ResponseWriter, r *http.Request) {
	status := GitStatus{Staged: []string{}, Unstaged: []string{}, Untracked: []string{}}
	if h.git(w, r, "status", nil, &status) {
		apierr.WriteJSON(w, http.StatusOK, status)
	}
}

func (h *WorkspaceHandler) GitAdd(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Files []string `json:"files"`
	}
	if readWorkspaceJSON(w, r, &input) && h.git(w, r, "add", input.Files, nil) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *WorkspaceHandler) GitCommit(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Message string `json:"message"`
	}
	if !readWorkspaceJSON(w, r, &input) {
		return
	}
	if strings.TrimSpace(input.Message) == "" || len(input.Message) > 4096 || strings.ContainsRune(input.Message, 0) {
		apierr.WriteError(w, http.StatusBadRequest, "bad_request", "invalid commit message")
		return
	}
	var result struct {
		Hash string `json:"hash"`
	}
	if h.git(w, r, "commit", []string{input.Message}, &result) {
		_, err := hex.DecodeString(result.Hash)
		if err != nil || (len(result.Hash) != 40 && len(result.Hash) != 64) {
			apierr.WriteError(w, http.StatusBadGateway, "invalid_commit", "workspace manager did not return a full commit hash")
			return
		}
		apierr.WriteJSON(w, http.StatusOK, result)
	}
}

func (h *WorkspaceHandler) GitBranch(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Branch string `json:"branch"`
	}
	if !readWorkspaceJSON(w, r, &input) {
		return
	}
	if !workspaceinput.ValidBranch(input.Branch) {
		apierr.WriteError(w, http.StatusBadRequest, "bad_request", "invalid branch name")
		return
	}
	if h.git(w, r, "branch", []string{input.Branch}, nil) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *WorkspaceHandler) GitPush(w http.ResponseWriter, r *http.Request) {
	h.gitTransfer(w, r, "push")
}

func (h *WorkspaceHandler) GitPull(w http.ResponseWriter, r *http.Request) {
	h.gitTransfer(w, r, "pull")
}

func (h *WorkspaceHandler) gitTransfer(w http.ResponseWriter, r *http.Request, command string) {
	var input struct {
		Remote string `json:"remote"`
		Branch string `json:"branch"`
	}
	if r.ContentLength != 0 && !readWorkspaceJSON(w, r, &input) {
		return
	}
	if input.Remote != "" && input.Remote != "origin" {
		apierr.WriteError(w, http.StatusBadRequest, "bad_request", "only the origin remote is supported")
		return
	}
	if input.Branch != "" && !workspaceinput.ValidBranch(input.Branch) {
		apierr.WriteError(w, http.StatusBadRequest, "bad_request", "invalid branch name")
		return
	}
	if h.git(w, r, command, []string{input.Remote, input.Branch}, nil) {
		w.WriteHeader(http.StatusNoContent)
	}
}

// ProxyIDE forwards authorized project requests to the workspace IDE
// (code-server) WebSocket. For remote workers, it uses the authenticated
// worker tunnel. The WebSocket upgrade is forwarded through the tunnel.
func (h *WorkspaceHandler) ProxyIDE(w http.ResponseWriter, r *http.Request) {
	workspace, _, ok := h.workspace(w, r, identity.PermWorkspaceRead)
	if !ok {
		return
	}
	if h.engine == nil || h.routes == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, "proxy_unavailable", "IDE routing is unavailable")
		return
	}
	if workspace.WorkloadID == "" {
		apierr.WriteError(w, http.StatusServiceUnavailable, "ide_unavailable", "workspace has no assigned IDE workload")
		return
	}
	route, err := h.routes.RouteLookup(r.Context(), workspace.WorkloadID)
	if err != nil || route.ProjectID != workspaceProjectID(workspace) {
		apierr.WriteError(w, http.StatusServiceUnavailable, "ide_unavailable", "workspace has no live route")
		return
	}
	workload, err := h.engine.Repo.Get(r.Context(), workspace.WorkloadID)
	if err != nil || workload.Submission.Service != "workspace" || workload.CancelRequested || !liveServiceRoute(route, workload, time.Now()) {
		apierr.WriteError(w, http.StatusServiceUnavailable, "ide_unavailable", "workspace assignment is no longer live")
		return
	}
	transport := &http.Transport{DisableKeepAlives: true, ResponseHeaderTimeout: 60 * time.Second}
	host := "kamui-workspace-" + workspace.ID + ":8080"
	if route.WorkerID == core.LocalWorker {
		resolver, ok := h.engine.Executor.(ContainerResolver)
		if !ok {
			apierr.WriteError(w, http.StatusServiceUnavailable, "proxy_unavailable", "local IDE resolver is unavailable")
			return
		}
		addr, err := resolver.ContainerServiceAddress(r.Context(), route.WorkloadID, route.Attempt)
		if err != nil {
			apierr.WriteError(w, http.StatusServiceUnavailable, "ide_unavailable", "local workspace is unreachable")
			return
		}
		host = net.JoinHostPort(addr, strconv.Itoa(route.Port))
	} else {
		if h.hub == nil || h.hub.Get(route.WorkerID) == nil {
			apierr.WriteError(w, http.StatusServiceUnavailable, "ide_unavailable", "the assigned worker has no live tunnel")
			return
		}
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			tunnel := h.hub.Get(route.WorkerID)
			if tunnel == nil {
				return nil, routing.ErrTunnelClosed
			}
			return tunnel.DialContext(ctx, route.WorkloadID, route.Fence, route.Port)
		}
	}
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(req *httputil.ProxyRequest) {
			req.Out.URL.Scheme = "http"
			req.Out.URL.Host = host
			prefix := "/v1/workspaces/" + workspace.ID + "/ide"
			req.Out.URL.Path = strings.TrimPrefix(req.In.URL.Path, prefix)
			req.Out.URL.RawPath = strings.TrimPrefix(req.In.URL.EscapedPath(), prefix)
			if req.Out.URL.Path == "" {
				req.Out.URL.Path = "/"
			}
			for _, header := range []string{"Authorization", "Cookie", "X-Kamui-Token", "X-CSRF-Token"} {
				req.Out.Header.Del(header)
			}
		},
		ModifyResponse: func(response *http.Response) error {
			response.Header.Del("Set-Cookie")
			response.Header.Set("Cache-Control", "no-store")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			apierr.WriteError(w, http.StatusBadGateway, "ide_unavailable", "the workspace IDE could not complete the request")
		},
	}
	proxy.ServeHTTP(w, r)
}

// IdleShutdown manually triggers the idle workspace check.
// POST /v1/workspaces/idle-shutdown
func (h *WorkspaceHandler) IdleShutdown(w http.ResponseWriter, r *http.Request) {
	projectID := requestedProjectID(r, "")
	if _, ok := h.authorizeProject(w, r, projectID, identity.PermWorkspaceWrite); !ok {
		return
	}
	if err := h.checkIdleWorkspaces(r.Context(), projectID); err != nil {
		var failure *managerFailure
		if errors.As(err, &failure) {
			failure.write(w)
		} else {
			slog.Warn("workspace idle check", "error", err)
			apierr.WriteError(w, http.StatusInternalServerError, "idle_shutdown_failed", "could not reconcile idle workspaces")
		}
		return
	}
	apierr.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// IDEActivity accepts only the coordinator operator credential used by the
// private Console after it has validated the editor's current session.
func (h *WorkspaceHandler) IDEActivity(w http.ResponseWriter, r *http.Request) {
	if p, ok := auth.FromContext(r.Context()); !ok || p.AuthMethod != "operator_token" {
		apierr.WriteError(w, http.StatusForbidden, "forbidden", "operator credential required")
		return
	}
	if err := h.recordActivity(r.PathValue("id"), r.URL.Query().Get("watch") == "1"); err != nil {
		slog.Warn("record workspace IDE activity", "error", err)
		apierr.WriteError(w, http.StatusInternalServerError, "storage_error", "could not record workspace activity")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
