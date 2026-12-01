package ops

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/auth"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/runtime"
)

func TestDockerPostgresRecovery(t *testing.T) {
	if os.Getenv("KAMUI_TEST_DOCKER_POSTGRES") != "1" {
		t.Skip("requires Docker Engine and a locally provisioned postgres:17-alpine image")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	var nonce [8]byte
	rand.Read(nonce[:])
	scope := fmt.Sprintf("kamui-pg-test-%x", nonce)
	executor, err := core.NewDockerExecutor(cli, scope)
	if err != nil {
		t.Fatal(err)
	}
	manager := httptest.NewServer(auth.Middleware("disposable-manager-token")(core.BridgeHandler(executor)))
	defer manager.Close()
	bridge, err := core.NewBridge(manager.URL, "disposable-manager-token")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	repo, err := core.Open(ctx, filepath.Join(root, "core.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	artifacts := runtime.NewStore(repo.DB(), "test-master", root)
	engine := core.NewEngine(repo, bridge, nil)
	engine.Volumes = artifacts
	engine.EnvResolver = func(ctx context.Context, project string, env map[string]string) (map[string]string, error) {
		resolved, _, err := artifacts.ResolveEnv(ctx, project, env)
		return resolved, err
	}
	if err := engine.Register(ctx); err != nil {
		t.Fatal(err)
	}
	s := NewStore(repo.DB(), repo)
	s.SetPostgresRecovery(bridge, engine.EnvResolver, "test-signing-key")
	done := make(chan struct{})
	go func() { defer close(done); engine.Run(ctx) }()
	var dbs []Database
	defer func() {
		cancel()
		<-done
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		for _, db := range dbs {
			w, err := repo.Get(cleanup, db.WorkloadID)
			if err != nil || w.Attempt == 0 {
				continue
			}
			ref := core.ExecutionRef{WorkloadID: w.ID, Attempt: w.Attempt}
			_ = bridge.Stop(cleanup, ref)
			if err := bridge.Remove(cleanup, ref); err != nil {
				t.Error(err)
			}
		}
		items, err := cli.VolumeList(cleanup, volume.ListOptions{Filters: filters.NewArgs(filters.Arg("label", "dev.nimbuslabs.kamui.executor-scope="+scope))})
		if err != nil {
			t.Error(err)
		}
		for _, item := range items.Volumes {
			if err := cli.VolumeRemove(cleanup, item.Name, false); err != nil {
				t.Error(err)
			}
		}
		networks, err := exec.CommandContext(cleanup, "docker", "network", "ls", "--quiet", "--filter", "label=dev.nimbuslabs.kamui.executor-scope="+scope).Output()
		if err == nil {
			for _, id := range strings.Fields(string(networks)) {
				if err := cli.NetworkRemove(cleanup, id); err != nil {
					t.Error(err)
				}
			}
		}
	}()
	waitRunning := func(db Database) (Database, string) {
		t.Helper()
		name := db.Name
		for ctx.Err() == nil {
			w, err := repo.Get(ctx, db.WorkloadID)
			if err != nil {
				t.Fatal(err)
			}
			if w.State.Terminal() {
				t.Fatalf("database %s ended in %s: %q", name, w.State, w.LogTail)
			}
			if w.State == core.Running {
				ids, err := exec.CommandContext(ctx, "docker", "ps", "--quiet", "--filter", "label=dev.nimbuslabs.kamui.workload="+w.ID).Output()
				if err != nil || len(strings.Fields(string(ids))) != 1 {
					t.Fatalf("managed container discovery: %s %v", ids, err)
				}
				return db, strings.TrimSpace(string(ids))
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal(ctx.Err())
		return Database{}, ""
	}
	start := func(name string) (Database, string) {
		t.Helper()
		if err := artifacts.PutSecret(ctx, "default", "db-"+name+"-password", "fixture-strong-credential", "local-admin"); err != nil {
			t.Fatal(err)
		}
		db, err := s.CreateDatabase(ctx, "default", name, "postgres", "17", core.Resources{}, "local-admin")
		if err != nil {
			t.Fatal(err)
		}
		dbs = append(dbs, db)
		return waitRunning(db)
	}
	psql := func(container, db, sql string) string {
		t.Helper()
		args := []string{"exec", container, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", db, "-c", sql}
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("psql failed: %v %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	source, sourceID := start("backup-source")
	psql(sourceID, source.Name, "CREATE TABLE ledger(id int PRIMARY KEY, label text); INSERT INTO ledger VALUES (1,'quartz'), (9,'mica');")
	var archive bytes.Buffer
	if err := s.DatabaseBackup(ctx, "default", source.ID, &archive); err != nil {
		t.Fatal(err)
	}
	destination, destID := start("backup-destination")
	if _, err := s.DatabaseRestore(ctx, "default", source.ID, bytes.NewReader(archive.Bytes())); err == nil {
		t.Fatal("restore accepted its own source instance")
	}
	corrupt := bytes.Clone(archive.Bytes())
	corrupt[len(corrupt)-1] ^= 1
	if _, err := s.DatabaseRestore(ctx, "default", destination.ID, bytes.NewReader(corrupt)); err == nil {
		t.Fatal("restore accepted tampered archive")
	}
	database, err := s.DatabaseRestore(ctx, "default", destination.ID, bytes.NewReader(archive.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	const query = "SELECT id, label FROM ledger ORDER BY id"
	if original, restored := psql(sourceID, source.Name, query), psql(destID, database, query); original != "1|quartz\n9|mica" || restored != original {
		t.Fatalf("source %q, restore %q", original, restored)
	} else {
		manifest, _, _ := bytes.Cut(archive.Bytes(), []byte("\n"))
		var meta postgresManifest
		if err := json.Unmarshal(manifest, &meta); err != nil {
			t.Fatal(err)
		}
		t.Logf("independent database %s restored rows %q; archive sha256:%s, %d bytes", database, restored, meta.SHA256, meta.Bytes)
	}
	if err := s.DeleteDatabase(ctx, "default", source.ID); err == nil {
		t.Fatal("active database deletion was accepted")
	}
	if err := s.StopDatabase(ctx, "default", source.ID); err != nil {
		t.Fatal(err)
	}
	for {
		w, err := repo.Get(ctx, source.WorkloadID)
		if err != nil {
			t.Fatal(err)
		}
		if w.State.Terminal() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	started, err := s.StartDatabase(ctx, "default", source.ID, "local-admin")
	if err != nil || started.WorkloadID == source.WorkloadID || started.Volume != source.Volume {
		t.Fatalf("start on original volume: %+v, %v", started, err)
	}
	dbs = append(dbs, started)
	_, startedContainer := waitRunning(started)
	if got := psql(startedContainer, started.Name, query); got != "1|quartz\n9|mica" {
		t.Fatalf("records after stop/start: %q", got)
	}
	t.Log("same-volume stop/start preserved both original rows")
	if err := s.DatabaseBackup(ctx, "foreign", source.ID, io.Discard); err != ErrNotFound {
		t.Fatalf("foreign backup returned %v", err)
	}
}
