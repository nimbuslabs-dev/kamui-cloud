package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/apierr"
)

type bridgeInput struct {
	Ref  ExecutionRef  `json:"ref"`
	Spec ContainerSpec `json:"spec"`
}

// BridgeHandler runs on the private Workspace Manager network, behind its bearer middleware.
func BridgeHandler(executor Executor) http.Handler {
	mux := http.NewServeMux()
	if postgres, ok := executor.(postgresRecoveryExecutor); ok {
		registerPostgresBridge(mux, postgres)
	}
	if volumeBackend, ok := executor.(bridgeVolumeBackend); ok {
		registerVolumeBridge(mux, volumeBackend)
	}
	if stager, ok := executor.(ArtifactStager); ok {
		mux.HandleFunc("POST /internal/core/docker/staging/artifact", func(w http.ResponseWriter, r *http.Request) {
			values := r.URL.Query()
			attempt, err := strconv.Atoi(values.Get("attempt"))
			if err != nil || attempt < 1 || r.ContentLength < 0 || r.ContentLength > maxArtifactInput {
				apierr.WriteError(w, http.StatusUnprocessableEntity, "invalid_container", "invalid artifact staging request")
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()
			ref := ExecutionRef{WorkloadID: values.Get("workload"), Attempt: attempt}
			err = stager.StageArtifact(ctx, ref, values.Get("artifact"), r.ContentLength, r.Header.Get("X-Checksum-Sha256"), http.MaxBytesReader(w, r.Body, maxArtifactInput))
			switch {
			case errors.Is(err, ErrInvalidContainer):
				apierr.WriteError(w, http.StatusUnprocessableEntity, "invalid_container", err.Error())
			case err != nil:
				slog.Warn("stage artifact on the Docker Engine", "workload_id", ref.WorkloadID, "error", err)
				apierr.WriteError(w, http.StatusServiceUnavailable, "runtime_unavailable", "artifact staging failed")
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		})
	}
	if collector, ok := executor.(OutputCollector); ok {
		mux.HandleFunc("GET /internal/core/docker/staging/output", func(w http.ResponseWriter, r *http.Request) {
			values := r.URL.Query()
			attempt, err := strconv.Atoi(values.Get("attempt"))
			if err != nil || attempt < 1 {
				http.Error(w, "invalid output attempt", http.StatusBadRequest)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), volumeTransferTimeout)
			defer cancel()
			ref := ExecutionRef{WorkloadID: values.Get("workload"), Attempt: attempt}
			started := false
			err = collector.StreamOutput(ctx, ref, values.Get("path"), func(size int64, body io.Reader) error {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
				w.WriteHeader(http.StatusOK)
				started = true
				_, err := io.CopyN(w, body, size)
				return err
			})
			if err != nil && !started {
				if errors.Is(err, ErrOutputNotFound) {
					http.NotFound(w, r)
				} else {
					http.Error(w, "output staging unavailable", http.StatusServiceUnavailable)
				}
			}
		})
	}
	mux.HandleFunc("POST /internal/core/docker/{operation}", func(w http.ResponseWriter, r *http.Request) {
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		d.DisallowUnknownFields()
		var input bridgeInput
		if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF {
			apierr.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid execution request")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		var (
			result any = struct{}{}
			err    error
		)
		switch r.PathValue("operation") {
		case "capacity":
			result, err = executor.Capacity(ctx)
		case "create":
			err = executor.Create(ctx, input.Ref, input.Spec)
		case "start":
			err = executor.Start(ctx, input.Ref)
		case "inspect":
			result, err = executor.Inspect(ctx, input.Ref)
		case "stop":
			err = executor.Stop(ctx, input.Ref)
		case "remove":
			err = executor.Remove(ctx, input.Ref)
		case "sample":
			if sampler, ok := executor.(WorkloadSampler); ok {
				result, err = sampler.SampleWorkload(ctx, input.Ref)
			} else {
				err = ErrInvalidContainer
			}
		case "logs":
			result, err = executor.Logs(ctx, input.Ref)
		default:
			apierr.WriteError(w, http.StatusNotFound, "not_found", "unknown execution operation")
			return
		}
		switch {
		case err == nil:
			apierr.WriteJSON(w, http.StatusOK, result)
		case errors.Is(err, ErrInvalidContainer):
			apierr.WriteError(w, http.StatusUnprocessableEntity, "invalid_container", err.Error())
		default:
			slog.Warn("Docker execution operation failed", "operation", r.PathValue("operation"), "workload_id", input.Ref.WorkloadID, "error", err)
			apierr.WriteError(w, http.StatusServiceUnavailable, "runtime_unavailable", "Docker execution operation failed")
		}
	})
	return mux
}

type Bridge struct {
	baseURL string
	token   string
	client  *http.Client
}

func NewBridge(baseURL, token string) (*Bridge, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("invalid Workspace Manager URL")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Bridge{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		client: &http.Client{
			Timeout:       9 * time.Second,
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (b *Bridge) call(ctx context.Context, operation string, input bridgeInput, dst any) error {
	payload, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/internal/core/docker/"+operation, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+b.token)
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 256<<10))
	if resp.StatusCode == http.StatusUnprocessableEntity {
		var detail apierr.ErrorResponse
		if err := decoder.Decode(&detail); err != nil {
			return err
		}
		return fmt.Errorf("%w: %s", ErrInvalidContainer, detail.Error.Message)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Docker bridge %s returned HTTP %d", operation, resp.StatusCode)
	}
	return decoder.Decode(dst)
}

func (b *Bridge) Capacity(ctx context.Context) (DockerCapacity, error) {
	var capacity DockerCapacity
	err := b.call(ctx, "capacity", bridgeInput{}, &capacity)
	return capacity, err
}

func (b *Bridge) Create(ctx context.Context, ref ExecutionRef, spec ContainerSpec) error {
	return b.call(ctx, "create", bridgeInput{Ref: ref, Spec: spec}, &struct{}{})
}

func (b *Bridge) StageArtifact(ctx context.Context, ref ExecutionRef, id string, size int64, checksum string, body io.Reader) error {
	values := url.Values{"workload": {ref.WorkloadID}, "attempt": {strconv.Itoa(ref.Attempt)}, "artifact": {id}}
	if size == 0 {
		body = http.NoBody
	} else {
		body = io.LimitReader(body, size)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/internal/core/docker/staging/artifact?"+values.Encode(), body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Authorization", "Bearer "+b.token)
	req.Header.Set("X-Checksum-Sha256", checksum)
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnprocessableEntity {
		return fmt.Errorf("%w: Docker bridge rejected staged artifact", ErrInvalidContainer)
	}
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("Docker bridge artifact staging returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (b *Bridge) StreamOutput(ctx context.Context, ref ExecutionRef, path string, consume func(int64, io.Reader) error) error {
	values := url.Values{"workload": {ref.WorkloadID}, "attempt": {strconv.Itoa(ref.Attempt)}, "path": {path}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.baseURL+"/internal/core/docker/staging/output?"+values.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	cli := *b.client
	cli.Timeout = volumeTransferTimeout
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrOutputNotFound
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength < 0 || resp.ContentLength > maxArtifactInput {
		return fmt.Errorf("Docker bridge output staging returned HTTP %d or an invalid length", resp.StatusCode)
	}
	return consume(resp.ContentLength, resp.Body)
}

func (b *Bridge) Start(ctx context.Context, ref ExecutionRef) error {
	return b.call(ctx, "start", bridgeInput{Ref: ref}, &struct{}{})
}

func (b *Bridge) Inspect(ctx context.Context, ref ExecutionRef) (ExecutionStatus, error) {
	var status ExecutionStatus
	err := b.call(ctx, "inspect", bridgeInput{Ref: ref}, &status)
	return status, err
}

func (b *Bridge) Stop(ctx context.Context, ref ExecutionRef) error {
	return b.call(ctx, "stop", bridgeInput{Ref: ref}, &struct{}{})
}

func (b *Bridge) Remove(ctx context.Context, ref ExecutionRef) error {
	return b.call(ctx, "remove", bridgeInput{Ref: ref}, &struct{}{})
}

func (b *Bridge) Logs(ctx context.Context, ref ExecutionRef) (string, error) {
	var logs string
	err := b.call(ctx, "logs", bridgeInput{Ref: ref}, &logs)
	return logs, err
}
