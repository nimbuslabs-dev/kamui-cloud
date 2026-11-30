package core

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/errdefs"
)

const (
	attemptVolumeLabel = "dev.nimbuslabs.kamui.attempt-volume"
	maxArtifactInput   = int64(1) << 30
)

type ArtifactStager interface {
	StageArtifact(context.Context, ExecutionRef, string, int64, string, io.Reader) error
}

func (e *Engine) stageArtifactInputs(ctx context.Context, w Workload, ref ExecutionRef) error {
	if len(w.Submission.Artifacts) == 0 {
		return nil
	}
	stager, ok := e.Executor.(ArtifactStager)
	if !ok || e.OpenArtifact == nil {
		return fmt.Errorf("%w: artifact staging is unavailable on the assigned executor", ErrInvalidContainer)
	}
	staged := make(map[string]bool, len(w.Submission.Artifacts))
	for _, artifact := range w.Submission.Artifacts {
		if staged[artifact.ArtifactID] {
			continue
		}
		body, size, checksum, err := e.OpenArtifact(ctx, w.ProjectID, artifact.ArtifactID)
		if err != nil {
			return err
		}
		if err := errors.Join(stager.StageArtifact(ctx, ref, artifact.ArtifactID, size, checksum, body), body.Close()); err != nil {
			return err
		}
		staged[artifact.ArtifactID] = true
	}
	return nil
}

func (d *DockerExecutor) attemptVolumeName(ref ExecutionRef, purpose string) string {
	return d.name(ref) + "-" + purpose
}

func (d *DockerExecutor) ownsAttemptVolume(item volume.Volume, ref ExecutionRef, purpose string) bool {
	return item.Name == d.attemptVolumeName(ref, purpose) && item.Driver == "local" && item.Scope == "local" && len(item.Options) == 0 &&
		item.Labels[scopeLabel] == d.scope && item.Labels[workloadLabel] == ref.WorkloadID &&
		item.Labels[attemptLabel] == strconv.Itoa(ref.Attempt) && item.Labels[attemptVolumeLabel] == purpose
}

func (d *DockerExecutor) ensureAttemptVolume(ctx context.Context, ref ExecutionRef, purpose string) (volume.Volume, error) {
	name := d.attemptVolumeName(ref, purpose)
	item, err := d.client.VolumeInspect(ctx, name)
	if errdefs.IsNotFound(err) {
		item, err = d.client.VolumeCreate(ctx, volume.CreateOptions{Name: name, Driver: "local", Labels: map[string]string{
			scopeLabel: d.scope, workloadLabel: ref.WorkloadID, attemptLabel: strconv.Itoa(ref.Attempt), attemptVolumeLabel: purpose,
		}})
	}
	if err == nil && !d.ownsAttemptVolume(item, ref, purpose) {
		return volume.Volume{}, fmt.Errorf("%w: attempt volume ownership mismatch", ErrInvalidContainer)
	}
	return item, err
}

func (d *DockerExecutor) removeAttemptVolume(ctx context.Context, ref ExecutionRef, purpose string) error {
	name := d.attemptVolumeName(ref, purpose)
	item, err := d.client.VolumeInspect(ctx, name)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil || !d.ownsAttemptVolume(item, ref, purpose) {
		return err
	}
	if err := d.removeVolumeHelper(ctx, helperName(name, ""), name, ""); err != nil {
		return err
	}
	err = d.client.VolumeRemove(ctx, name, false)
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

func artifactFileName(id string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(id))) }

func (d *DockerExecutor) StageArtifact(ctx context.Context, ref ExecutionRef, id string, size int64, checksum string, body io.Reader) error {
	digest, err := hex.DecodeString(strings.TrimPrefix(checksum, "sha256:"))
	if err != nil || !strings.HasPrefix(checksum, "sha256:") || len(digest) != sha256.Size || !strings.HasPrefix(id, "art-") ||
		len(id) > 64 || !validExecutionRef(ref) || size < 0 || size > maxArtifactInput {
		return fmt.Errorf("%w: invalid artifact input", ErrInvalidContainer)
	}
	item, err := d.ensureAttemptVolume(ctx, ref, "inputs")
	if err != nil {
		return err
	}
	return d.withVolumeHelper(ctx, item.Name, "", false, func(helper string) error {
		var header bytes.Buffer
		if err := tar.NewWriter(&header).WriteHeader(&tar.Header{Name: artifactFileName(id), Size: size, Mode: 0444, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		data := &io.LimitedReader{R: body, N: size}
		hash := sha256.New()
		padding := (512 - size%512) % 512
		archive := io.MultiReader(&header, io.TeeReader(data, hash), bytes.NewReader(make([]byte, padding+1024)))
		if err := d.client.CopyToContainer(ctx, helper, volumeMountPath, archive, container.CopyToContainerOptions{}); err != nil {
			return err
		}
		if data.N != 0 || !bytes.Equal(digest, hash.Sum(nil)) {
			return fmt.Errorf("%w: artifact input failed checksum or size verification", ErrInvalidContainer)
		}
		return nil
	})
}

func (d *DockerExecutor) addArtifactMounts(ctx context.Context, ref ExecutionRef, inputs []ArtifactMount, host *container.HostConfig) error {
	if len(inputs) == 0 {
		return nil
	}
	name := d.attemptVolumeName(ref, "inputs")
	item, err := d.client.VolumeInspect(ctx, name)
	if err != nil {
		return err
	}
	if !d.ownsAttemptVolume(item, ref, "inputs") {
		return fmt.Errorf("%w: artifact staging belongs to another attempt", ErrInvalidContainer)
	}
	for _, input := range inputs {
		if !strings.HasPrefix(input.Path, "/kamui/") || !validArtifactPath(input.Path) {
			return fmt.Errorf("%w: invalid artifact mount path", ErrInvalidContainer)
		}
		host.Mounts = append(host.Mounts, mount.Mount{Type: mount.TypeVolume, Source: name, Target: input.Path, ReadOnly: true,
			VolumeOptions: &mount.VolumeOptions{NoCopy: true, Subpath: artifactFileName(input.ArtifactID)}})
	}
	return nil
}
