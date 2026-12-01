package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"

	"github.com/spf13/cobra"
)

const maxDatabaseArchive = (128 << 20) + 4096

func (c *apiClient) databaseTransfer(ctx context.Context, path string, input io.Reader, output io.Writer, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+path, input)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if input != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return failure(6, "connection", "could not reach the coordinator")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		result, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return c.responseError(resp.StatusCode, result)
	}
	n, err := io.Copy(output, io.LimitReader(resp.Body, limit+1))
	if err == nil && (n > limit || (resp.ContentLength >= 0 && n != resp.ContentLength)) {
		err = failure(6, "response", "database transfer length is invalid")
	}
	return err
}

func (a *app) databaseBackup(cmd *cobra.Command, args []string) error {
	client, err := a.client()
	if err != nil {
		return err
	}
	path := svcProjectPath("/databases/" + args[0] + "/backup")
	output, _ := cmd.Flags().GetString("output")
	if output == "" {
		return client.databaseTransfer(cmd.Context(), path, nil, cmd.OutOrStdout(), maxDatabaseArchive)
	}
	file, err := os.OpenFile(output, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = errors.Join(client.databaseTransfer(cmd.Context(), path, nil, file, maxDatabaseArchive), file.Close())
	if err != nil {
		return errors.Join(err, os.Remove(output))
	}
	return nil
}

func (a *app) databaseRestore(cmd *cobra.Command, args []string) error {
	input, _ := cmd.Flags().GetString("input")
	var source io.Reader = cmd.InOrStdin()
	if input != "" {
		file, err := os.Open(input)
		if err != nil {
			return err
		}
		defer file.Close()
		source = file
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	path := svcProjectPath("/databases/" + args[0] + "/restore")
	return client.databaseTransfer(cmd.Context(), path, io.LimitReader(source, maxDatabaseArchive+1), cmd.OutOrStdout(), 64<<10)
}
