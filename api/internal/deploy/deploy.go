// Package deploy implements Kamui Deploy: real image builds from authorized
// Git sources or user Dockerfiles, revisioned runtime deployments scheduled
// through the shared workload engine, authenticated webhooks and rollback.
//
// Builds execute on the coordinator's trusted Docker daemon through the Go SDK
// with a bounded, materialized build context — build scripts never see the
// Docker socket, coordinator credentials or arbitrary host paths.
package deploy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/identity"
)

const (
	MaxBuildContextBytes = int64(50) << 20
	MaxBuildLogBytes     = 512 << 10
	BuildTimeout         = 15 * time.Minute
	MaxConcurrentBuilds  = 1
)

var (
	ErrNotFound  = errors.New("deployment not found")
	ErrConflict  = errors.New("conflict")
	ErrBadInput  = errors.New("invalid input")
	ErrForbidden = errors.New("forbidden")

	deployNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{1,62}$`)
	shaRe        = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	branchRe     = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)
	gitHosts     = map[string]bool{
		"github.com": true,
	}
)

type Store struct {
	db      *sql.DB
	ids     *identity.Store
	core    *core.Store
	builder *Builder

	routeCheck func(context.Context, core.Workload) error
	buildSem   chan struct{}
	nowFactory func() time.Time
}

// NewStore wires the deploy store. builder may be nil on hosts without a
// local Docker daemon; builds then fail with a clear status instead of being
// silently skipped.
func NewStore(db *sql.DB, ids *identity.Store, coreStore *core.Store, builder *Builder) *Store {
	return &Store{
		db: db, ids: ids, core: coreStore, builder: builder,
		buildSem:   make(chan struct{}, MaxConcurrentBuilds),
		nowFactory: func() time.Time { return time.Now().UTC() },
	}
}

func (s *Store) now() time.Time { return s.nowFactory() }

func validName(name string) bool { return deployNameRe.MatchString(name) }

// --- Deployment model ---------------------------------------------------------

type Deployment struct {
	ID                string            `json:"id"`
	ProjectID         string            `json:"project_id"`
	Name              string            `json:"name"`
	SourceKind        string            `json:"source_kind"`
	SourceRef         string            `json:"source_ref,omitempty"`
	BuildImage        string            `json:"build_image,omitempty"`
	CurrentRevision   int               `json:"current_revision"`
	CandidateRevision int               `json:"candidate_revision"`
	HealthyRevision   int               `json:"healthy_revision"`
	State             string            `json:"state"`
	Placement         string            `json:"placement"`
	WorkerID          string            `json:"worker_id,omitempty"`
	Resources         core.Resources    `json:"resources"`
	Env               map[string]string `json:"env,omitempty"`
	CreatedBy         string            `json:"created_by"`
	CreatedAt         time.Time         `json:"created_at"`
	UpdatedAt         time.Time         `json:"updated_at"`
}

type Revision struct {
	ID           string    `json:"id"`
	DeploymentID string    `json:"deployment_id"`
	Revision     int       `json:"revision"`
	Image        string    `json:"image"`
	ImageDigest  string    `json:"image_digest,omitempty"`
	SourceCommit string    `json:"source_commit,omitempty"`
	WorkloadID   string    `json:"workload_id,omitempty"`
	State        string    `json:"state"`
	Note         string    `json:"note,omitempty"`
	CreatedBy    string    `json:"created_by"`
	CreatedAt    time.Time `json:"created_at"`
}

type Build struct {
	ID           string     `json:"id"`
	DeploymentID string     `json:"deployment_id"`
	Revision     int        `json:"revision"`
	Status       string     `json:"status"`
	Reason       string     `json:"reason,omitempty"`
	CommitSHA    string     `json:"commit_sha,omitempty"`
	SourceBranch string     `json:"source_branch,omitempty"`
	Image        string     `json:"image,omitempty"`
	ImageDigest  string     `json:"image_digest,omitempty"`
	Log          string     `json:"log,omitempty"`
	StartedAt    time.Time  `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	CreatedBy    string     `json:"created_by"`
}

const deployColumns = "id,project_id,name,source_kind,source_ref,build_image,current_revision,healthy_revision,candidate_revision,state,placement,worker_id,resources,env,created_by,created_at,updated_at"

func scanDeployment(row interface{ Scan(...any) error }) (Deployment, error) {
	var d Deployment
	var resources, env []byte
	var createdAt, updatedAt int64
	if err := row.Scan(&d.ID, &d.ProjectID, &d.Name, &d.SourceKind, &d.SourceRef, &d.BuildImage,
		&d.CurrentRevision, &d.HealthyRevision, &d.CandidateRevision, &d.State, &d.Placement, &d.WorkerID,
		&resources, &env, &d.CreatedBy, &createdAt, &updatedAt); err != nil {
		return d, err
	}
	_ = json.Unmarshal(resources, &d.Resources)
	_ = json.Unmarshal(env, &d.Env)
	d.CreatedAt = time.Unix(0, createdAt).UTC()
	d.UpdatedAt = time.Unix(0, updatedAt).UTC()
	return d, nil
}

func (s *Store) CreateDeployment(ctx context.Context, projectID, name, sourceKind, sourceRef, buildImage, placement, workerID string, resources core.Resources, env map[string]string, actor string) (Deployment, error) {
	if !validName(name) {
		return Deployment{}, fmt.Errorf("%w: deployment names must be lowercase letters, digits and dashes", ErrBadInput)
	}
	switch sourceKind {
	case "git", "dockerfile", "image":
	default:
		return Deployment{}, fmt.Errorf("%w: source must be git, dockerfile or image", ErrBadInput)
	}
	if sourceKind == "git" {
		if err := ValidateGitSource(sourceRef); err != nil {
			return Deployment{}, err
		}
	}
	if placement == "" {
		placement = core.PlacementAuto
	}
	if placement != core.PlacementAuto && placement != core.PlacementManual && placement != core.PlacementPreferred {
		return Deployment{}, fmt.Errorf("%w: invalid placement mode", ErrBadInput)
	}
	if placement == core.PlacementManual && workerID == "" {
		return Deployment{}, fmt.Errorf("%w: manual placement requires a worker", ErrBadInput)
	}
	if resources.CPUMillis == 0 {
		resources.CPUMillis = 250
	}
	if resources.MemoryBytes == 0 {
		resources.MemoryBytes = 128 << 20
	}
	if err := resources.Validate(); err != nil {
		return Deployment{}, err
	}
	if len(env) > 32 {
		return Deployment{}, fmt.Errorf("%w: too many environment entries", ErrBadInput)
	}
	now := s.now()
	envData, _ := json.Marshal(env)
	resData, _ := json.Marshal(resources)
	id := newID("dep")
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO deployments(id,project_id,name,source_kind,source_ref,build_image,current_revision,healthy_revision,state,placement,worker_id,resources,env,created_by,created_at,updated_at) "+
			"VALUES(?,?,?,?,?,?,'0','0','created',?,?,?,?,?,?,?)",
		id, projectID, name, sourceKind, sourceRef, buildImage, placement, workerID, resData, envData, actor, now.UnixNano(), now.UnixNano())
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return Deployment{}, fmt.Errorf("%w: a deployment with this name exists in the project", ErrConflict)
		}
		return Deployment{}, err
	}
	return s.GetDeployment(ctx, projectID, id)
}

func (s *Store) GetDeployment(ctx context.Context, projectID, id string) (Deployment, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+deployColumns+" FROM deployments WHERE id=? AND project_id=?", id, projectID)
	deployment, err := scanDeployment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Deployment{}, ErrNotFound
	}
	return deployment, err
}

func (s *Store) FindDeployment(ctx context.Context, projectID, name string) (Deployment, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+deployColumns+" FROM deployments WHERE project_id=? AND name=?", projectID, name)
	deployment, err := scanDeployment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Deployment{}, ErrNotFound
	}
	return deployment, err
}

func (s *Store) GetDeploymentByPath(ctx context.Context, projectID, id string) (Deployment, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+deployColumns+" FROM deployments WHERE id=? AND project_id=?", id, projectID)
	deployment, err := scanDeployment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Deployment{}, ErrNotFound
	}
	return deployment, err
}

func (s *Store) ListDeployments(ctx context.Context, projectID string) ([]Deployment, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+deployColumns+" FROM deployments WHERE project_id=? ORDER BY created_at DESC LIMIT 100", projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Deployment, 0)
	for rows.Next() {
		deployment, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, deployment)
	}
	return items, rows.Err()
}

func (s *Store) DeleteDeployment(ctx context.Context, projectID, id string) error {
	result, err := s.db.ExecContext(ctx, "DELETE FROM deployments WHERE id=? AND project_id=?", id, projectID)
	if err != nil {
		return err
	}
	if count, _ := result.RowsAffected(); count == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Revisions and builds -------------------------------------------------------

func scanRevision(row interface{ Scan(...any) error }) (Revision, error) {
	var rev Revision
	var createdAt int64
	if err := row.Scan(&rev.ID, &rev.DeploymentID, &rev.Revision, &rev.Image, &rev.ImageDigest,
		&rev.SourceCommit, &rev.WorkloadID, &rev.State, &rev.Note, &rev.CreatedBy, &createdAt); err != nil {
		return rev, err
	}
	rev.CreatedAt = time.Unix(0, createdAt).UTC()
	return rev, nil
}

const revisionColumns = "id,deployment_id,revision,image,image_digest,source_commit,workload_id,state,note,created_by,created_at"

func (s *Store) ListRevisions(ctx context.Context, deploymentID string) ([]Revision, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+revisionColumns+" FROM deployment_revisions WHERE deployment_id=? ORDER BY revision DESC LIMIT 50", deploymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Revision, 0)
	for rows.Next() {
		revision, err := scanRevision(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, revision)
	}
	return items, rows.Err()
}

func (s *Store) GetRevision(ctx context.Context, deploymentID string, revision int) (Revision, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+revisionColumns+" FROM deployment_revisions WHERE deployment_id=? AND revision=?", deploymentID, revision)
	rev, err := scanRevision(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Revision{}, ErrNotFound
	}
	return rev, err
}

func scanBuild(row interface{ Scan(...any) error }) (Build, error) {
	var b Build
	var started, finished sql.NullInt64
	if err := row.Scan(&b.ID, &b.DeploymentID, &b.Revision, &b.Status, &b.Reason, &b.CommitSHA,
		&b.Image, &b.ImageDigest, &b.Log, &started, &finished, &b.CreatedBy, &b.SourceBranch); err != nil {
		return b, err
	}
	b.StartedAt = time.Unix(0, started.Int64).UTC()
	if finished.Valid {
		t := time.Unix(0, finished.Int64).UTC()
		b.FinishedAt = &t
	}
	return b, nil
}

const buildColumns = "id,deployment_id,revision,status,reason,commit_sha,image,image_digest,log,started_at,finished_at,created_by,source_branch"

func (s *Store) ListBuilds(ctx context.Context, deploymentID string, limit int) ([]Build, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+buildColumns+" FROM builds WHERE deployment_id=? ORDER BY started_at DESC LIMIT ?", deploymentID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Build, 0)
	for rows.Next() {
		build, err := scanBuild(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, build)
	}
	return items, rows.Err()
}

// TriggerBuild records a build and executes it on the bounded build queue.
// It returns immediately; inspect the build for progress.
func (s *Store) TriggerBuild(ctx context.Context, deployment Deployment, commit, branch, gitToken string, dockerfile []byte, actor string) (Build, error) {
	if commit != "" && branch != "" {
		return Build{}, fmt.Errorf("%w: select either a commit or a branch", ErrBadInput)
	}
	if deployment.SourceKind != "git" && (commit != "" || branch != "") {
		return Build{}, fmt.Errorf("%w: only Git sources accept a commit or branch", ErrBadInput)
	}
	return s.triggerBuild(ctx, buildInput{
		Deployment: deployment, Commit: commit, Branch: branch, GitToken: gitToken,
		Dockerfile: dockerfile, Build: Build{CreatedBy: actor},
	}, WebhookTrigger{})
}

func (s *Store) TriggerWebhookBuild(ctx context.Context, trigger WebhookTrigger) (Build, error) {
	if trigger.Deployment.SourceKind != "git" || trigger.webhookID == "" {
		return Build{}, fmt.Errorf("%w: valid webhook with a Git source required", ErrBadInput)
	}
	return s.triggerBuild(ctx, buildInput{
		Deployment: trigger.Deployment, Commit: trigger.commit, Branch: trigger.Branch,
		Build: Build{CreatedBy: trigger.Actor},
	}, trigger)
}

func (s *Store) triggerBuild(ctx context.Context, input buildInput, webhook WebhookTrigger) (Build, error) {
	if !ValidCommit(input.Commit) || !validBranch(input.Branch) {
		return Build{}, fmt.Errorf("%w: provide a Git SHA prefix or a valid branch name", ErrBadInput)
	}
	d := input.Deployment
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Build{}, err
	}
	defer tx.Rollback()
	if webhook.webhookID != "" {
		// A valid signature checked before this transaction may have raced
		// deletion. Recheck the hook as part of the build admission.
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM deploy_webhooks
			WHERE id=? AND project_id=? AND deployment_id=? AND enabled=1)`,
			webhook.webhookID, d.ProjectID, d.ID).Scan(&active); err != nil {
			return Build{}, err
		}
		if !active {
			return Build{}, ErrNotFound
		}
		build, err := scanBuild(tx.QueryRowContext(ctx, "SELECT "+buildColumns+" FROM builds WHERE webhook_delivery=? AND webhook_delivery<>''",
			webhook.deliveryKey))
		if !errors.Is(err, sql.ErrNoRows) {
			return build, err
		}
	}
	if s.builder == nil {
		return Build{}, fmt.Errorf("%w: this coordinator has no image builder (requires a local Docker daemon)", ErrForbidden)
	}
	select {
	case s.builder.queue <- struct{}{}:
	default:
		return Build{}, fmt.Errorf("%w: build queue is full; try again shortly", ErrConflict)
	}
	queued := false
	defer func() {
		if !queued {
			<-s.builder.queue
		}
	}()
	var nextRevision int
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision),0)+1 FROM (
		SELECT revision FROM deployment_revisions WHERE deployment_id=?
		UNION ALL SELECT revision FROM builds WHERE deployment_id=?
	)`, d.ID, d.ID).Scan(&nextRevision)
	if err != nil {
		return Build{}, err
	}
	now := s.now()
	build := Build{
		ID: strings.ReplaceAll(newID("bld"), "-", ""), DeploymentID: d.ID, Revision: nextRevision,
		Status: "queued", CommitSHA: input.Commit, SourceBranch: input.Branch, StartedAt: now, CreatedBy: input.Build.CreatedBy,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO builds(id,deployment_id,revision,status,commit_sha,started_at,created_by,source_branch,webhook_delivery)
		VALUES(?,?,?,?,?,?,?,?,?)`, build.ID, d.ID, build.Revision, build.Status, build.CommitSHA,
		now.UnixNano(), build.CreatedBy, build.SourceBranch, webhook.deliveryKey); err != nil {
		return Build{}, err
	}
	if webhook.webhookID != "" {
		if _, err := tx.ExecContext(ctx, "UPDATE deploy_webhooks SET deliveries=deliveries+1 WHERE id=?", webhook.webhookID); err != nil {
			return Build{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Build{}, err
	}
	queued = true
	input.Build = build
	go s.runBuild(input)
	return build, nil
}

type buildInput struct {
	Build      Build
	Deployment Deployment
	Commit     string
	Branch     string
	GitToken   string
	Dockerfile []byte
}

func (s *Store) runBuild(input buildInput) {
	defer func() { <-s.builder.queue }()
	s.buildSem <- struct{}{}
	defer func() { <-s.buildSem }()
	ctx, cancel := context.WithTimeout(context.Background(), BuildTimeout)
	defer cancel()
	err := s.executeBuild(ctx, input)
	if err != nil {
		finish, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, updateErr := s.db.ExecContext(finish, "UPDATE builds SET status='failed',reason=?,finished_at=? WHERE id=?",
			err.Error(), s.now().UnixNano(), input.Build.ID); updateErr != nil {
			slog.Error("record deployment build failure", "build_id", input.Build.ID, "error", updateErr)
		}
	}
}

func (s *Store) executeBuild(ctx context.Context, input buildInput) error {
	if _, err := s.db.ExecContext(ctx, "UPDATE builds SET status='building' WHERE id=?", input.Build.ID); err != nil {
		return err
	}
	var result buildResult
	image := fmt.Sprintf("kamui-deploy/%s:%d", input.Deployment.ID, input.Build.Revision)
	switch input.Deployment.SourceKind {
	case "git":
		result = s.builder.BuildFromGit(ctx, input.Deployment.SourceRef, input.Commit, input.Branch, input.GitToken, image)
	case "dockerfile":
		result = s.builder.BuildFromDockerfile(ctx, input.Dockerfile, image)
	case "image":
		image = input.Deployment.SourceRef
		result = s.builder.ResolveImage(ctx, image)
	default:
		return errors.New("unknown deployment source kind")
	}
	if result.Err != nil {
		return result.Err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UnixNano()
	if _, err := tx.ExecContext(ctx, `INSERT INTO deployment_revisions(id,deployment_id,revision,image,image_digest,source_commit,state,created_by,created_at)
		VALUES(?,?,?,?,?,?,'built',?,?)`, strings.ReplaceAll(newID("rev"), "-", ""), input.Deployment.ID, input.Build.Revision,
		image, result.Digest, result.Commit, input.Build.CreatedBy, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE builds SET status='succeeded',commit_sha=?,image=?,image_digest=?,finished_at=? WHERE id=?`,
		result.Commit, image, result.Digest, now, input.Build.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetBuild(ctx context.Context, buildID string) (Build, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+buildColumns+" FROM builds WHERE id=?", buildID)
	build, err := scanBuild(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Build{}, ErrNotFound
	}
	return build, err
}

// ReleaseRevision registers a candidate and its workload atomically. Only
// reconciliation can move the active revision pointer.
func (s *Store) ReleaseRevision(ctx context.Context, deployment Deployment, revision int, actor string) (Revision, error) {
	d, err := s.GetDeployment(ctx, deployment.ProjectID, deployment.ID)
	if err != nil {
		return Revision{}, err
	}
	rev, err := s.GetRevision(ctx, d.ID, revision)
	if err != nil {
		return Revision{}, err
	}
	if rev.WorkloadID != "" && (d.CurrentRevision == revision || d.CandidateRevision == revision) {
		w, err := s.core.Get(ctx, rev.WorkloadID)
		if err != nil {
			return Revision{}, err
		}
		if !w.State.Terminal() {
			if w.CancelRequested {
				return Revision{}, fmt.Errorf("%w: this revision is stopping", ErrConflict)
			}
			return rev, nil
		}
	}
	if d.CandidateRevision != 0 {
		return Revision{}, fmt.Errorf("%w: another candidate is already in progress", ErrConflict)
	}
	if rev.WorkloadID != "" && d.CurrentRevision != revision {
		w, err := s.core.Get(ctx, rev.WorkloadID)
		if err != nil {
			return Revision{}, err
		}
		if !w.State.Terminal() {
			return Revision{}, fmt.Errorf("%w: wait for the previous attempt of this revision to stop", ErrConflict)
		}
	}
	submission := core.Submission{
		Service: "deploy", Kind: "service", Image: rev.Image, ImageDigest: rev.ImageDigest, Env: d.Env,
		Network: "private", Placement: d.Placement, WorkerID: d.WorkerID, Priority: 50, Resources: d.Resources,
		HealthCheck: &core.HealthCheck{Kind: "http", Port: 8080, Path: "/"},
	}
	submission.SetScope(d.ProjectID, actor)
	if err := submission.Normalize(); err != nil {
		return Revision{}, fmt.Errorf("%w: %v", ErrBadInput, err)
	}
	key := "deploy:" + d.ID + ":" + uuid.NewString()
	_, _, err = s.core.SubmitForProjectWith(ctx, d.ProjectID, actor, submission, key, func(tx *sql.Tx, workload core.Workload) error {
		result, err := tx.ExecContext(ctx, `UPDATE deployments SET candidate_revision=?,
			state=CASE WHEN current_revision=0 THEN 'queued' ELSE state END, updated_at=?
			WHERE id=? AND candidate_revision=0 AND current_revision=? AND state<>'stopping'`,
			revision, s.now().UnixNano(), d.ID, d.CurrentRevision)
		if err := requireDeploymentChange(result, err); err != nil {
			return err
		}
		// A stopped active revision can be restarted as a candidate without
		// exposing its new runtime before readiness.
		if d.CurrentRevision == revision {
			if _, err := tx.ExecContext(ctx, "UPDATE deployments SET current_revision=0, state='queued' WHERE id=?", d.ID); err != nil {
				return err
			}
		}
		result, err = tx.ExecContext(ctx, "UPDATE deployment_revisions SET workload_id=?, state='candidate' WHERE id=? AND workload_id=?",
			workload.ID, rev.ID, rev.WorkloadID)
		return requireDeploymentChange(result, err)
	})
	if err != nil {
		return Revision{}, err
	}
	return s.GetRevision(ctx, d.ID, revision)
}

func requireDeploymentChange(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: deployment state changed", ErrConflict)
	}
	return nil
}

// SyncDeploymentState checks the candidate on each inspection and proxy access;
// route registration can occur after the worker first reports RUNNING.
func (s *Store) SyncDeploymentState(ctx context.Context, deployment *Deployment) error {
	if deployment.CandidateRevision != 0 {
		if err := s.reconcileCandidate(ctx, *deployment); err != nil && !errors.Is(err, ErrConflict) {
			return err
		}
	}
	d, err := s.GetDeployment(ctx, deployment.ProjectID, deployment.ID)
	if err != nil {
		return err
	}
	if d.CurrentRevision != 0 {
		rev, err := s.GetRevision(ctx, d.ID, d.CurrentRevision)
		if err != nil {
			return err
		}
		w, err := s.core.Get(ctx, rev.WorkloadID)
		if err != nil {
			return err
		}
		state := deploymentWorkloadState(w.State)
		if w.CancelRequested && !w.State.Terminal() {
			state = "stopping"
		}
		if state != d.State {
			_, err = s.db.ExecContext(ctx, "UPDATE deployments SET state=?,updated_at=? WHERE id=? AND current_revision=? AND state=?",
				state, s.now().UnixNano(), d.ID, d.CurrentRevision, d.State)
			if err != nil {
				return err
			}
			d, err = s.GetDeployment(ctx, d.ProjectID, d.ID)
			if err != nil {
				return err
			}
		}
	}
	*deployment = d
	return nil
}

// RunReconciliation evaluates candidates in bounded batches without making
// deployment activation depend on an inspection or an incoming request.
func (s *Store) RunReconciliation(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	cursor := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			next, err := s.reconcileCandidates(ctx, cursor)
			if err != nil && ctx.Err() == nil {
				slog.Error("reconcile deployment candidates", "error", err)
			}
			cursor = next
		}
	}
}

func (s *Store) reconcileCandidates(ctx context.Context, cursor string) (string, error) {
	const batchSize = 16
	rows, err := s.db.QueryContext(ctx, "SELECT "+deployColumns+" FROM deployments WHERE candidate_revision<>0 AND id>? ORDER BY id LIMIT ?", cursor, batchSize)
	if err != nil {
		return cursor, err
	}
	defer rows.Close()
	var batch []Deployment
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return cursor, err
		}
		batch = append(batch, d)
	}
	if err := rows.Err(); err != nil {
		return cursor, err
	}
	if err := rows.Close(); err != nil {
		return cursor, err
	}
	for _, d := range batch {
		if err := s.reconcileCandidate(ctx, d); err != nil && !errors.Is(err, ErrConflict) && ctx.Err() == nil {
			slog.Error("reconcile deployment candidate", "deployment_id", d.ID, "error", err)
		}
	}
	if len(batch) < batchSize {
		return "", nil
	}
	return batch[len(batch)-1].ID, nil
}

func deploymentWorkloadState(state core.State) string {
	switch state {
	case core.Running:
		return "running"
	case core.Unhealthy:
		return "unhealthy"
	case core.Starting, core.Assigned:
		return "releasing"
	case core.Queued, core.Pending:
		return "queued"
	case core.Stopped, core.Cancelled:
		return "stopped"
	case core.Stopping:
		return "stopping"
	default:
		return "failed"
	}
}

func candidateDeploymentState(state core.State) string {
	if state == core.Pending || state == core.Queued {
		return "queued"
	}
	return "releasing"
}

// SetRouteCheck configures the assignment-aware application probe.
func (s *Store) SetRouteCheck(fn func(context.Context, core.Workload) error) {
	s.routeCheck = fn
}

func (s *Store) reconcileCandidate(ctx context.Context, d Deployment) error {
	rev, err := s.GetRevision(ctx, d.ID, d.CandidateRevision)
	if err != nil {
		return err
	}
	w, err := s.core.Get(ctx, rev.WorkloadID)
	if err != nil {
		return err
	}
	if w.ProjectID != d.ProjectID || w.Submission.Service != "deploy" || w.Submission.Kind != "service" {
		return fmt.Errorf("invalid candidate workload association")
	}

	const readinessBudget = 90 * time.Second
	state := "candidate"
	finished := w.State.Terminal() || w.CancelRequested
	if finished {
		state = "failed"
	} else if w.State != core.Queued && w.State != core.Pending {
		state = "starting_candidate"
	}
	a := w.Assignment
	ready := !finished && w.State == core.Running && a != nil && a.LeaseUntil.After(s.now()) && s.routeCheck != nil &&
		s.routeCheck(ctx, w) == nil
	if ready {
		state = "active"
	} else if a != nil && !a.Deadline.IsZero() && s.now().After(a.Deadline.Add(readinessBudget)) {
		state, finished = "failed", true
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !ready && !finished && state == rev.State && d.State != "created" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	switch {
	case ready:
		// Recheck the workload snapshot in the write transaction. The network
		// probe ran outside SQLite and might have raced a lease or state change.
		var snapshot []byte
		if err := tx.QueryRowContext(ctx, "SELECT snapshot FROM workloads WHERE id=? AND project_id=?", w.ID, d.ProjectID).Scan(&snapshot); err != nil {
			return err
		}
		var live core.Workload
		if err := json.Unmarshal(snapshot, &live); err != nil {
			return err
		}
		if live.State != core.Running || live.CancelRequested || live.Assignment == nil || live.Attempt != w.Attempt ||
			live.Assignment.Fence != a.Fence || live.Assignment.WorkerID != a.WorkerID ||
			live.Assignment.RuntimeID != a.RuntimeID || !live.Assignment.LeaseUntil.After(s.now()) {
			return ErrConflict
		}
		if a.WorkerID != core.LocalWorker {
			var routeValid bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM service_routes r
				JOIN remote_workers worker ON worker.id=r.worker_id AND worker.status IN ('approved','draining')
				WHERE r.workload_id=? AND r.project_id=? AND r.worker_id=? AND r.attempt=? AND r.fence=?
				AND r.expires_at>? AND r.kind='http' AND r.port=?)`,
				w.ID, d.ProjectID, a.WorkerID, w.Attempt, a.Fence, s.now().UnixNano(), 8080).Scan(&routeValid)
			if err != nil {
				return err
			}
			if !routeValid {
				return ErrConflict
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE deployments SET current_revision=?, healthy_revision=?,
			candidate_revision=0,state='running',updated_at=? WHERE id=? AND candidate_revision=? AND current_revision=?`,
			rev.Revision, rev.Revision, s.now().UnixNano(), d.ID, rev.Revision, d.CurrentRevision)
		if err := requireDeploymentChange(result, err); err != nil {
			return err
		}
		if d.CurrentRevision != 0 {
			var previousWorkload string
			if err := tx.QueryRowContext(ctx, "UPDATE deployment_revisions SET state='previously_healthy' WHERE deployment_id=? AND revision=? RETURNING workload_id",
				d.ID, d.CurrentRevision).Scan(&previousWorkload); err != nil {
				return err
			}
			if err := s.core.CancelInTransaction(ctx, tx, previousWorkload); err != nil {
				return err
			}
		}
	case finished:
		result, err := tx.ExecContext(ctx, `UPDATE deployments SET candidate_revision=0,state=CASE WHEN current_revision=0 THEN 'failed' ELSE state END,
			updated_at=? WHERE id=? AND candidate_revision=?`, s.now().UnixNano(), d.ID, rev.Revision)
		if err := requireDeploymentChange(result, err); err != nil {
			return err
		}
		if err := s.core.CancelInTransaction(ctx, tx, w.ID); err != nil {
			return err
		}
	default:
		result, err := tx.ExecContext(ctx, `UPDATE deployments SET state=CASE WHEN current_revision=0 THEN ? ELSE state END,
			updated_at=? WHERE id=? AND candidate_revision=?`, candidateDeploymentState(w.State), s.now().UnixNano(), d.ID, rev.Revision)
		if err := requireDeploymentChange(result, err); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE deployment_revisions SET state=?,
		last_healthy_at=CASE WHEN ?='active' THEN ? ELSE last_healthy_at END WHERE id=? AND workload_id=?`,
		state, state, s.now().UnixNano(), rev.ID, w.ID)
	if err := requireDeploymentChange(result, err); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Rollback(ctx context.Context, deployment Deployment, actor string) (Revision, error) {
	d, err := s.GetDeployment(ctx, deployment.ProjectID, deployment.ID)
	if err != nil {
		return Revision{}, err
	}
	var previous int
	err = s.db.QueryRowContext(ctx, `SELECT revision FROM deployment_revisions WHERE deployment_id=?
		AND last_healthy_at>0 AND revision<>? ORDER BY last_healthy_at DESC,revision DESC LIMIT 1`, d.ID, d.CurrentRevision).Scan(&previous)
	if errors.Is(err, sql.ErrNoRows) {
		return Revision{}, fmt.Errorf("%w: no previous healthy revision to roll back to", ErrConflict)
	}
	if err != nil {
		return Revision{}, err
	}
	return s.ReleaseRevision(ctx, d, previous, actor)
}

// StopRuntime cancels the active and candidate workloads in one transaction.
func (s *Store) StopRuntime(ctx context.Context, deployment Deployment) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	d, err := scanDeployment(tx.QueryRowContext(ctx, "SELECT "+deployColumns+" FROM deployments WHERE id=? AND project_id=?", deployment.ID, deployment.ProjectID))
	if err != nil {
		return err
	}
	if d.CurrentRevision == 0 && d.CandidateRevision == 0 {
		return ErrNotFound
	}
	for _, number := range []int{d.CurrentRevision, d.CandidateRevision} {
		if number == 0 {
			continue
		}
		rev, err := scanRevision(tx.QueryRowContext(ctx, "SELECT "+revisionColumns+" FROM deployment_revisions WHERE deployment_id=? AND revision=?", d.ID, number))
		if err != nil {
			return err
		}
		if err := s.core.CancelInTransaction(ctx, tx, rev.WorkloadID); err != nil {
			return err
		}
		if number == d.CandidateRevision {
			if _, err := tx.ExecContext(ctx, "UPDATE deployment_revisions SET state='stopped' WHERE id=?", rev.ID); err != nil {
				return err
			}
		}
	}
	state := "stopping"
	if d.CurrentRevision == 0 {
		state = "stopped"
	}
	if _, err := tx.ExecContext(ctx, "UPDATE deployments SET state=?,candidate_revision=0,updated_at=? WHERE id=?", state, s.now().UnixNano(), d.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) StartRuntime(ctx context.Context, deployment Deployment, actor string) error {
	revision := deployment.CurrentRevision
	if revision == 0 {
		err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(revision),0) FROM deployment_revisions WHERE deployment_id=?", deployment.ID).Scan(&revision)
		if err != nil {
			return err
		}
	}
	if revision == 0 {
		return fmt.Errorf("%w: nothing has been built yet", ErrConflict)
	}
	_, err := s.ReleaseRevision(ctx, deployment, revision, actor)
	return err
}

// --- Webhooks ---------------------------------------------------------------------

type Webhook struct {
	ID           string    `json:"id"`
	ProjectID    string    `json:"project_id"`
	DeploymentID string    `json:"deployment_id"`
	Secret       string    `json:"-"`
	BranchFilter string    `json:"branch_filter,omitempty"`
	Enabled      bool      `json:"enabled"`
	CreatedAt    time.Time `json:"created_at"`
	Deliveries   int       `json:"deliveries"`
}

func (s *Store) CreateWebhook(ctx context.Context, projectID, deploymentID, branchFilter, actor string) (Webhook, string, error) {
	if !validBranch(branchFilter) {
		return Webhook{}, "", fmt.Errorf("%w: invalid branch filter", ErrBadInput)
	}
	deployment, err := s.GetDeployment(ctx, projectID, deploymentID)
	if err != nil {
		return Webhook{}, "", err
	}
	if deployment.SourceKind != "git" {
		return Webhook{}, "", fmt.Errorf("%w: webhooks require a Git source", ErrBadInput)
	}
	secret, err := identity.NewSecretToken("whsec", 24)
	if err != nil {
		return Webhook{}, "", err
	}
	id := strings.ReplaceAll(newID("whk"), "-", "")
	now := s.now().UnixNano()
	_, err = s.db.ExecContext(ctx,
		"INSERT INTO deploy_webhooks(id,project_id,deployment_id,secret,branch_filter,enabled,created_at) VALUES(?,?,?,?,?,1,?)",
		id, projectID, deploymentID, secret, branchFilter, now)
	if err != nil {
		return Webhook{}, "", err
	}
	return Webhook{ID: id, ProjectID: projectID, DeploymentID: deploymentID, Secret: secret,
		BranchFilter: branchFilter, Enabled: true, CreatedAt: time.Unix(0, now).UTC()}, secret, nil
}

func (s *Store) ListWebhooks(ctx context.Context, deploymentID string) ([]Webhook, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id,project_id,deployment_id,branch_filter,enabled,created_at,deliveries FROM deploy_webhooks WHERE deployment_id=? ORDER BY created_at DESC", deploymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Webhook, 0)
	for rows.Next() {
		var w Webhook
		var enabled, createdAt int
		if err := rows.Scan(&w.ID, &w.ProjectID, &w.DeploymentID, &w.BranchFilter, &enabled, &createdAt, &w.Deliveries); err != nil {
			return nil, err
		}
		w.Enabled = enabled == 1
		w.CreatedAt = time.Unix(0, int64(createdAt)).UTC()
		items = append(items, w)
	}
	return items, rows.Err()
}

func (s *Store) DeleteWebhook(ctx context.Context, projectID, webhookID string) error {
	result, err := s.db.ExecContext(ctx, "DELETE FROM deploy_webhooks WHERE id=? AND project_id=?", webhookID, projectID)
	if err != nil {
		return err
	}
	if count, _ := result.RowsAffected(); count == 0 {
		return ErrNotFound
	}
	return nil
}

type WebhookTrigger struct {
	Deployment  Deployment
	Branch      string
	Actor       string
	commit      string
	webhookID   string
	deliveryKey string
}

// MatchWebhook authenticates a signed delivery. Signature is HMAC-SHA256 over
// the timestamp header value followed by the exact body with no separator.
func (s *Store) MatchWebhook(ctx context.Context, webhookID, signature, timestamp string, body []byte) (WebhookTrigger, error) {
	var w Webhook
	var enabled, createdAt int
	err := s.db.QueryRowContext(ctx,
		"SELECT id,project_id,deployment_id,secret,branch_filter,enabled,created_at,deliveries FROM deploy_webhooks WHERE id=? AND enabled=1", webhookID).
		Scan(&w.ID, &w.ProjectID, &w.DeploymentID, &w.Secret, &w.BranchFilter, &enabled, &createdAt, &w.Deliveries)
	if errors.Is(err, sql.ErrNoRows) {
		return WebhookTrigger{}, ErrNotFound
	}
	if err != nil {
		return WebhookTrigger{}, err
	}
	w.CreatedAt = time.Unix(0, int64(createdAt)).UTC()
	stamp, err := strconv.ParseInt(timestamp, 10, 64)
	now := s.now()
	if err != nil || now.Sub(time.Unix(stamp, 0)) > 5*time.Minute || time.Unix(stamp, 0).After(now.Add(time.Minute)) {
		return WebhookTrigger{}, fmt.Errorf("%w: stale or invalid timestamp", ErrForbidden)
	}
	mac := hmac.New(sha256.New, []byte(w.Secret))
	mac.Write([]byte(timestamp))
	mac.Write(body)
	expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return WebhookTrigger{}, fmt.Errorf("%w: signature mismatch", ErrForbidden)
	}
	var payload struct {
		Branch string `json:"branch"`
		Commit string `json:"commit"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || !ValidCommit(payload.Commit) || !validBranch(payload.Branch) ||
		(payload.Commit == "" && payload.Branch == "") {
		return WebhookTrigger{}, fmt.Errorf("%w: delivery requires a valid branch or commit", ErrBadInput)
	}
	branch := strings.TrimPrefix(payload.Branch, "refs/heads/")
	if w.BranchFilter != "" && branch != strings.TrimPrefix(w.BranchFilter, "refs/heads/") {
		return WebhookTrigger{}, fmt.Errorf("%w: branch %s does not match the trigger filter", ErrForbidden, branch)
	}
	deployment, err := s.GetDeployment(ctx, w.ProjectID, w.DeploymentID)
	if err != nil {
		return WebhookTrigger{}, err
	}
	return WebhookTrigger{Deployment: deployment, Branch: branch, Actor: "webhook:" + w.ID, commit: payload.Commit,
		webhookID: w.ID, deliveryKey: w.ID + ":" + signature}, nil
}

func (s *Store) GetDeploymentByID(ctx context.Context, id string) (Deployment, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+deployColumns+" FROM deployments WHERE id=?", id)
	deployment, err := scanDeployment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Deployment{}, ErrNotFound
	}
	return deployment, err
}

// --- Source validation -------------------------------------------------------------

// ValidateGitSource accepts only explicit https GitHub URLs of trusted hosts.
func ValidateGitSource(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return fmt.Errorf("%w: repository source must be an https URL", ErrBadInput)
	}
	if !gitHosts[parsed.Hostname()] {
		return fmt.Errorf("%w: repository host %s is not an authorized source", ErrBadInput, parsed.Hostname())
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("%w: repository URL must not carry credentials, query or fragment", ErrBadInput)
	}
	return nil
}

func ValidCommit(sha string) bool { return sha == "" || shaRe.MatchString(sha) }

func validBranch(branch string) bool {
	if branch == "" {
		return true
	}
	if !branchRe.MatchString(branch) || strings.HasPrefix(branch, "-") || strings.Contains(branch, "..") || strings.HasSuffix(branch, ".") {
		return false
	}
	for _, part := range strings.Split(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
