package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
)

var restoreDBName = regexp.MustCompile(`^restore_[a-f0-9]{32}$`)

// PostgresExec exposes only native managed PostgreSQL recovery operations.
func (d *DockerExecutor) PostgresExec(ctx context.Context, ref ExecutionRef, runtimeID, operation, database, password string, input io.Reader, output io.Writer) error {
	capacity, err := d.Capacity(ctx)
	if err != nil || capacity.ID != runtimeID {
		return fmt.Errorf("%w: database assignment belongs to a different Docker engine", ErrInvalidContainer)
	}
	item, err := d.find(ctx, ref)
	if err != nil {
		return err
	}
	if item.ContainerJSONBase == nil || item.State == nil || !item.State.Running ||
		item.Config.Labels[postgresLabel] != "1" || item.State.Health == nil || item.State.Health.Status != container.Healthy ||
		!slices.ContainsFunc(item.Config.Env, func(env string) bool { return strings.HasPrefix(env, "POSTGRES_DB=") }) {
		return fmt.Errorf("%w: the managed PostgreSQL attempt is not running", ErrInvalidContainer)
	}
	var args []string
	switch operation {
	case "backup":
		if !slices.Contains(item.Config.Env, "POSTGRES_DB="+database) {
			return fmt.Errorf("%w: the source database does not match the managed attempt", ErrInvalidContainer)
		}
		args = []string{"pg_dump", "--format=custom", "--dbname", database}
	case "create":
		args = []string{"createdb", "--template", "template0", "--", database}
	case "restore":
		args = []string{"pg_restore", "--format=custom", "--single-transaction", "--no-owner", "--no-privileges", "--dbname", database}
	case "drop":
		args = []string{"dropdb", "--if-exists", "--", database}
	default:
		return fmt.Errorf("%w: unknown PostgreSQL recovery operation", ErrInvalidContainer)
	}
	if operation != "backup" && !restoreDBName.MatchString(database) {
		return fmt.Errorf("%w: invalid PostgreSQL restore destination", ErrInvalidContainer)
	}
	cmd := append([]string{"timeout", "-k", "2", "50"}, args...)
	exec, err := d.client.ContainerExecCreate(ctx, item.ID, container.ExecOptions{
		Cmd: cmd, AttachStdin: input != nil, AttachStdout: true, AttachStderr: true,
		Env:  []string{"PGHOST=127.0.0.1", "PGUSER=postgres", "PGPASSWORD=" + password, "PGCONNECT_TIMEOUT=5"},
		User: "70:70",
	})
	if err != nil {
		return errors.New("starting managed PostgreSQL recovery tool failed")
	}
	stream, err := d.client.ContainerExecAttach(ctx, exec.ID, container.ExecAttachOptions{})
	if err != nil {
		return errors.New("attaching managed PostgreSQL recovery tool failed")
	}
	defer stream.Close()
	stop := context.AfterFunc(ctx, stream.Close)
	defer stop()
	if output == nil {
		output = io.Discard
	}
	if input != nil {
		done := make(chan error, 1)
		go func() {
			_, err := io.Copy(stream.Conn, input)
			done <- errors.Join(err, stream.CloseWrite())
		}()
		_, err = stdcopy.StdCopy(output, io.Discard, stream.Reader)
		stream.Close()
		err = errors.Join(err, <-done)
	} else {
		_, err = stdcopy.StdCopy(output, io.Discard, stream.Reader)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("transferring PostgreSQL recovery data: %w", err)
	}
	state, err := d.client.ContainerExecInspect(ctx, exec.ID)
	if err != nil || state.Running || state.ExitCode != 0 {
		return fmt.Errorf("managed PostgreSQL %s failed; check database readiness and the current project credential", operation)
	}
	return nil
}
