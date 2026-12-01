package core

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

// Bound both manager-side transfers even if the coordinator is interrupted.
const postgresTransferLimit = 128 << 20

type postgresRecoveryExecutor interface {
	PostgresExec(context.Context, ExecutionRef, string, string, string, string, io.Reader, io.Writer) error
}

func registerPostgresBridge(mux *http.ServeMux, executor postgresRecoveryExecutor) {
	mux.HandleFunc("POST /internal/core/docker/postgres/{operation}", func(w http.ResponseWriter, r *http.Request) {
		values := r.URL.Query()
		attempt, err := strconv.Atoi(values.Get("attempt"))
		password, decodeErr := base64.RawURLEncoding.DecodeString(r.Header.Get("X-Kamui-Postgres-Credential"))
		if err != nil || attempt < 1 || decodeErr != nil || len(password) == 0 || len(password) > 16<<10 {
			http.Error(w, "invalid managed PostgreSQL recovery request", http.StatusBadRequest)
			return
		}
		op := r.PathValue("operation")
		var file *os.File
		if op == "backup" || op == "restore" {
			file, err = os.CreateTemp("", "kamui-postgres-bridge-*")
			if err != nil {
				http.Error(w, "managed PostgreSQL transfer unavailable", http.StatusServiceUnavailable)
				return
			}
			defer os.Remove(file.Name())
			defer file.Close()
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		var input io.Reader
		var output io.Writer
		if op == "restore" {
			n, err := io.Copy(file, io.LimitReader(r.Body, postgresTransferLimit+1))
			if err != nil || n == 0 || n > postgresTransferLimit {
				http.Error(w, "invalid managed PostgreSQL archive length", http.StatusBadRequest)
				return
			}
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				http.Error(w, "managed PostgreSQL transfer unavailable", http.StatusServiceUnavailable)
				return
			}
			input = file
		}
		if op == "backup" {
			output = &postgresBoundedWriter{writer: file, remaining: postgresTransferLimit}
		}
		ref := ExecutionRef{WorkloadID: values.Get("workload"), Attempt: attempt}
		if err := executor.PostgresExec(ctx, ref, values.Get("engine"), op, values.Get("database"), string(password), input, output); err != nil {
			if errors.Is(err, errPostgresTransferLimit) {
				http.Error(w, "managed PostgreSQL archive exceeds 128 MiB", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "managed PostgreSQL operation failed", http.StatusServiceUnavailable)
			return
		}
		if op != "backup" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		size, err := file.Seek(0, io.SeekCurrent)
		if err == nil {
			_, err = file.Seek(0, io.SeekStart)
		}
		if err != nil {
			http.Error(w, "managed PostgreSQL transfer unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.Copy(w, file)
	})
}

var errPostgresTransferLimit = errors.New("managed PostgreSQL archive exceeds 128 MiB")

type postgresBoundedWriter struct {
	writer    io.Writer
	remaining int64
}

func (w *postgresBoundedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errPostgresTransferLimit
	}
	n, err := w.writer.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func (b *Bridge) PostgresExec(ctx context.Context, ref ExecutionRef, engineID, operation, database, password string, input io.Reader, output io.Writer) error {
	values := url.Values{"workload": {ref.WorkloadID}, "attempt": {strconv.Itoa(ref.Attempt)}, "engine": {engineID}, "database": {database}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.baseURL+"/internal/core/docker/postgres/"+operation+"?"+values.Encode(), input)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	req.Header.Set("X-Kamui-Postgres-Credential", base64.RawURLEncoding.EncodeToString([]byte(password)))
	client := *b.client
	client.Timeout = 65 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if operation == "backup" && resp.StatusCode == http.StatusOK && output != nil && resp.ContentLength >= 0 && resp.ContentLength <= postgresTransferLimit {
		_, err = io.CopyN(output, resp.Body, resp.ContentLength)
		return err
	}
	if operation != "backup" && resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return errPostgresTransferLimit
	}
	return fmt.Errorf("managed PostgreSQL %s returned HTTP %d", operation, resp.StatusCode)
}
