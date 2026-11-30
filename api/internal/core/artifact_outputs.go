package core

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/errdefs"
)

var ErrOutputNotFound = errors.New("declared output file was not produced")

const outputSubpath = "data"

type OutputCollector interface {
	StreamOutput(context.Context, ExecutionRef, string, func(int64, io.Reader) error) error
}

func (d *DockerExecutor) addOutputMount(ctx context.Context, ref ExecutionRef, host *container.HostConfig) error {
	item, err := d.ensureAttemptVolume(ctx, ref, "outputs")
	if err != nil {
		return err
	}
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	if err := tw.WriteHeader(&tar.Header{Name: outputSubpath, Mode: 0777, Typeflag: tar.TypeDir}); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := d.withVolumeHelper(ctx, item.Name, "", false, func(helper string) error {
		return d.client.CopyToContainer(ctx, helper, volumeMountPath, &archive, container.CopyToContainerOptions{})
	}); err != nil {
		return err
	}
	host.Mounts = append(host.Mounts, mount.Mount{Type: mount.TypeVolume, Source: item.Name, Target: "/out",
		VolumeOptions: &mount.VolumeOptions{NoCopy: true, Subpath: outputSubpath}})
	return nil
}

func (d *DockerExecutor) StreamOutput(ctx context.Context, ref ExecutionRef, path string, consume func(int64, io.Reader) error) error {
	if !strings.HasPrefix(path, "/out/") || !validArtifactPath(path) || !validExecutionRef(ref) {
		return ErrOutputNotFound
	}
	name := d.attemptVolumeName(ref, "outputs")
	item, err := d.client.VolumeInspect(ctx, name)
	if errdefs.IsNotFound(err) {
		return d.streamLegacyOutput(ctx, ref, path, consume)
	}
	if err != nil {
		return err
	}
	if !d.ownsAttemptVolume(item, ref, "outputs") {
		return ErrOutputNotFound
	}
	if !d.outputTransfers.TryLock() {
		return errors.New("output staging is busy")
	}
	defer d.outputTransfers.Unlock()
	return d.withVolumeHelper(ctx, name, "", true, func(helper string) error {
		parts := strings.Split(strings.TrimPrefix(path, "/out/"), "/")
		dir := volumeMountPath + "/" + outputSubpath
		for _, part := range parts[:len(parts)-1] {
			dir += "/" + part
			stat, err := d.client.ContainerStatPath(ctx, helper, dir)
			if errdefs.IsNotFound(err) || (err == nil && !stat.Mode.IsDir()) {
				return ErrOutputNotFound
			}
			if err != nil {
				return err
			}
		}
		body, stat, err := d.client.CopyFromContainer(ctx, helper, volumeMountPath+"/"+outputSubpath+strings.TrimPrefix(path, "/out"))
		if errdefs.IsNotFound(err) {
			return ErrOutputNotFound
		}
		if err != nil {
			return err
		}
		defer body.Close()
		if !stat.Mode.IsRegular() || stat.Size < 0 || stat.Size > maxArtifactInput {
			return ErrOutputNotFound
		}
		reader := tar.NewReader(body)
		header, err := reader.Next()
		if err != nil || header.Typeflag != tar.TypeReg || header.Size != stat.Size {
			return ErrOutputNotFound
		}
		return consume(stat.Size, reader)
	})
}

func (d *DockerExecutor) streamLegacyOutput(ctx context.Context, ref ExecutionRef, path string, consume func(int64, io.Reader) error) error {
	if d.outputRoot == "" {
		return ErrOutputNotFound
	}
	root, err := os.OpenRoot(filepath.Join(d.outputRoot, "outputs", fmt.Sprintf("%s-%d", ref.WorkloadID, ref.Attempt)))
	if errors.Is(err, os.ErrNotExist) {
		return ErrOutputNotFound
	}
	if err != nil {
		return err
	}
	defer root.Close()
	rel := strings.TrimPrefix(path, "/out/")
	info, err := root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxArtifactInput {
		return ErrOutputNotFound
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	file, err := root.Open(rel)
	if err != nil {
		return err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) || current.Size() != info.Size() {
		return ErrOutputNotFound
	}
	return consume(info.Size(), file)
}
