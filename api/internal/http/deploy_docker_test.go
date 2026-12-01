package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/google/uuid"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/auth"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/deploy"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/identity"
)

type fixtureGitHubTransport func(*http.Request) (*http.Response, error)

func (f fixtureGitHubTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// Run the Linux test binary inside an isolated Docker CLI container with the
// daemon's socket mounted. The test connects its own container to a fresh
// private Kamui project network so readiness and proxy requests reach apps.
func TestDockerGitDeployRollback(t *testing.T) {
	if os.Getenv("KAMUI_TEST_DOCKER_DEPLOY") != "1" {
		t.Skip("requires Linux Docker CLI test container and cached busybox:1.37")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()
	docker, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	scope := "kamui-deploy-test-" + uuid.NewString()
	executor, err := core.NewDockerExecutor(docker, scope)
	if err != nil {
		t.Fatal(err)
	}
	fixture := t.TempDir()
	git := func(args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = fixture
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	git("init", "-q")
	git("config", "user.name", "Acceptance fixture")
	git("config", "user.email", "fixture@example.test")
	archives := map[string][]byte{}
	var commits []string
	for _, label := range []string{"A", "B", "C"} {
		dockerfile := "FROM busybox:1.37\nCOPY index.html /site/index.html\nCMD [\"httpd\",\"-f\",\"-p\",\"8080\",\"-h\",\"/site\"]\n"
		if label == "C" {
			dockerfile = "FROM busybox:1.37\nCMD [\"sh\",\"-c\",\"exit 8\"]\n"
		}
		for name, value := range map[string]string{"Dockerfile": dockerfile, "index.html": "version " + label} {
			if err := os.WriteFile(filepath.Join(fixture, name), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
		}
		git("add", "Dockerfile", "index.html")
		git("commit", "-qm", label)
		sha := strings.TrimSpace(string(git("rev-parse", "HEAD")))
		commits = append(commits, sha)
		archives[sha] = git("archive", "--format=tar.gz", "--prefix=fixture/", sha)
	}
	git("branch", "release/blue", commits[1])
	branchCommit := strings.TrimSpace(string(git("rev-parse", "refs/heads/release/blue")))
	// Exercise the GitHub REST request boundary against archived bytes from a
	// real disposable local repository without external provider credentials.
	originalTransport := http.DefaultTransport
	defer func() { http.DefaultTransport = originalTransport }()
	http.DefaultTransport = fixtureGitHubTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.github.com" {
			return originalTransport.RoundTrip(req)
		}
		sha := filepath.Base(req.URL.Path)
		if strings.HasSuffix(req.URL.Path, "/commits/heads/release/blue") {
			sha = branchCommit
		}
		data, found := archives[sha]
		status := http.StatusOK
		switch {
		case !found:
			status = http.StatusNotFound
		case strings.Contains(req.URL.Path, "/commits/"):
			data = []byte(sha)
		case !strings.Contains(req.URL.Path, "/tarball/"):
			status = http.StatusNotFound
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(data)), Header: make(http.Header)}, nil
	})

	dbPath := filepath.Join(t.TempDir(), "deploy.sqlite")
	var (
		repo      *core.Store
		engine    *core.Engine
		ids       *identity.Store
		store     *deploy.Store
		mux       *http.ServeMux
		publicMux *http.ServeMux
		shutdown  func()
	)
	open := func() {
		t.Helper()
		repo, err = core.Open(ctx, dbPath)
		if err != nil {
			t.Fatal(err)
		}
		ids = identity.NewStore(repo.DB(), "test-master-secret-at-least-32-characters", "test-password-for-deploy")
		if err := ids.EnsureAdminBootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		engine = core.NewEngine(repo, executor, nil)
		if err := engine.Register(ctx); err != nil {
			t.Fatal(err)
		}
		store = deploy.NewStore(repo.DB(), ids, repo, deploy.NewBuilder(docker, t.TempDir()))
		mux = http.NewServeMux()
		publicMux = http.NewServeMux()
		newDeployHandler(store, ids, engine, nil, nil).register(mux, publicMux)
		runCtx, cancel := context.WithCancel(ctx)
		engineDone, deployDone := make(chan struct{}), make(chan struct{})
		go func() { defer close(engineDone); engine.Run(runCtx) }()
		go func() { defer close(deployDone); store.RunReconciliation(runCtx) }()
		shutdown = func() {
			cancel()
			<-engineDone
			<-deployDone
			repo.Close()
		}
	}
	open()
	defer func() {
		if shutdown != nil {
			shutdown()
		}
	}()
	project, err := ids.CreateProject(ctx, identity.LocalAdminID, scope, "", false)
	if err != nil {
		t.Fatal(err)
	}
	netName := core.ProjectNetworkName(project.ID)
	netResult, err := docker.NetworkCreate(ctx, netName, network.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	containerID, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	proxyPrincipal := identity.Principal{User: identity.User{ID: identity.LocalAdminID, IsSystemAdmin: true}}
	base := "/v1/projects/" + project.ID + "/deployments"
	var d deploy.Deployment
	var images []string
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if items, err := repo.List(cleanupCtx, false); err == nil {
			for _, item := range items {
				if item.Attempt > 0 {
					ref := core.ExecutionRef{WorkloadID: item.ID, Attempt: item.Attempt}
					_ = executor.Stop(cleanupCtx, ref)
					_ = executor.Remove(cleanupCtx, ref)
				}
			}
		}
		if err := docker.NetworkDisconnect(cleanupCtx, netResult.ID, containerID, false); err != nil {
			t.Error(err)
		}
		if err := docker.NetworkRemove(cleanupCtx, netResult.ID); err != nil {
			t.Error(err)
		}
		for _, tag := range images {
			if _, err := docker.ImageRemove(cleanupCtx, tag, image.RemoveOptions{}); err != nil {
				t.Error(err)
			}
		}
	}()
	if err := docker.NetworkConnect(ctx, netResult.ID, containerID, nil); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, authz bool) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		if authz {
			request = request.WithContext(auth.WithPrincipal(ctx, proxyPrincipal))
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		return response
	}
	want := func(method, path, body string, code int, dest any) {
		t.Helper()
		r := call(method, path, body, true)
		if r.Code != code {
			t.Fatalf("%s %s => %d %s, want %d", method, path, r.Code, r.Body, code)
		}
		if dest != nil {
			if err := json.Unmarshal(r.Body.Bytes(), dest); err != nil {
				t.Fatal(err)
			}
		}
	}
	poll := func(label string, fn func() bool) {
		t.Helper()
		for ctx.Err() == nil {
			if fn() {
				return
			}
			time.Sleep(150 * time.Millisecond)
		}
		t.Fatalf("waiting for %s: %v", label, ctx.Err())
	}
	want(http.MethodPost, base, `{"name":"git-build","source":"git","source_ref":"https://github.com/fixture/git-build"}`, http.StatusCreated, &d)
	path := base + "/" + d.ID
	proxy := path + "/proxy"
	assertApp := func(body string) {
		t.Helper()
		r := call(http.MethodGet, proxy, "", true)
		if r.Code != http.StatusOK || r.Body.String() != body {
			t.Fatalf("proxy => %d %q, want 200 %q", r.Code, r.Body.String(), body)
		}
		t.Logf("proxy => %d %q", r.Code, r.Body.String())
	}
	if r := call(http.MethodGet, proxy, "", false); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated proxy => %d", r.Code)
	}
	var webhookDelivery func() deploy.Build
	build := func(number int) {
		t.Helper()
		var job deploy.Build
		switch number {
		case 2:
			want(http.MethodPost, path+"/builds", `{"branch":"release/blue"}`, http.StatusAccepted, &job)
		case 3:
			var hook struct {
				Webhook     deploy.Webhook
				Secret      string
				DeliveryURL string `json:"delivery_url"`
			}
			want(http.MethodPost, path+"/webhooks", `{"branch_filter":"main"}`, http.StatusCreated, &hook)
			timestamp := strconv.FormatInt(time.Now().Unix(), 10)
			webhookDelivery = func() deploy.Build {
				t.Helper()
				body := fmt.Sprintf(`{"branch":"refs/heads/main","commit":%q}`, commits[2])
				mac := hmac.New(sha256.New, []byte(hook.Secret))
				mac.Write([]byte(timestamp))
				mac.Write([]byte(body))
				req := httptest.NewRequest(http.MethodPost, hook.DeliveryURL, strings.NewReader(body)).WithContext(ctx)
				req.Header.Set("X-Kamui-Timestamp", timestamp)
				req.Header.Set("X-Kamui-Signature", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
				w := httptest.NewRecorder()
				publicMux.ServeHTTP(w, req)
				if w.Code != http.StatusAccepted {
					t.Fatalf("signed webhook response => %d %s", w.Code, w.Body)
				}
				var build deploy.Build
				if err := json.Unmarshal(w.Body.Bytes(), &build); err != nil {
					t.Fatal(err)
				}
				return build
			}
			job = webhookDelivery()
			if duplicate := webhookDelivery(); duplicate.ID != job.ID {
				t.Fatalf("duplicate webhook created build %s, expected %s", duplicate.ID, job.ID)
			}
			history, err := store.ListWebhooks(ctx, d.ID)
			if err != nil || len(history) != 1 || history[0].Deliveries != 1 {
				t.Fatalf("webhook history = %+v, %v", history, err)
			}
			t.Logf("signed webhook retried and returned one build %s", job.ID)
		default:
			want(http.MethodPost, path+"/builds", fmt.Sprintf(`{"commit":%q}`, commits[number-1]), http.StatusAccepted, &job)
		}
		poll("Docker Git build", func() bool {
			job, err = store.GetBuild(ctx, job.ID)
			if err != nil || job.Status == "failed" {
				t.Fatalf("build revision %d: %+v %v", number, job, err)
			}
			return job.Status == "succeeded"
		})
		images = append(images, job.Image)
		if job.CommitSHA != commits[number-1] || job.Revision != number || job.ImageDigest == "" {
			t.Fatalf("build metadata: %+v", job)
		}
		if number == 2 && job.SourceBranch != "release/blue" {
			t.Fatalf("build branch metadata: %+v", job)
		}
		t.Logf("built revision %d from Git commit %s", number, job.CommitSHA)
		want(http.MethodPost, fmt.Sprintf("%s/revisions/%d/release", path, number), "", http.StatusAccepted, nil)
	}
	state := func(active, candidate int) bool {
		fresh, err := store.GetDeployment(ctx, project.ID, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		return fresh.CurrentRevision == active && fresh.CandidateRevision == candidate
	}
	build(1)
	poll("revision A activation", func() bool { return state(1, 0) })
	assertApp("version A")
	build(2)
	poll("revision B activation", func() bool { return state(2, 0) })
	assertApp("version B")
	first, err := store.GetRevision(ctx, d.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	poll("retired A workload stop", func() bool {
		item, err := repo.Get(ctx, first.WorkloadID)
		return err == nil && item.State.Terminal()
	})
	want(http.MethodPost, path+"/rollback", "", http.StatusAccepted, nil)
	poll("rollback activation", func() bool { return state(1, 0) })
	assertApp("version A")
	build(3)
	assertApp("version A")
	poll("broken candidate failure", func() bool { return state(1, 0) })
	broken, err := store.GetRevision(ctx, d.ID, 3)
	if err != nil || broken.State != "failed" {
		t.Fatalf("broken revision = %+v %v", broken, err)
	}
	assertApp("version A")
	shutdown()
	shutdown = nil
	open()
	if duplicate := webhookDelivery(); duplicate.Revision != 3 {
		t.Fatalf("webhook retry after restart changed revision: %+v", duplicate)
	}
	assertApp("version A")
	want(http.MethodPost, path+"/stop", "", http.StatusAccepted, nil)
	if r := call(http.MethodGet, proxy, "", true); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("revoked deployment proxy => %d", r.Code)
	}
	t.Log("unauthenticated request returned 401, stopped route returned 503")
}
