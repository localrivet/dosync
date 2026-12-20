package replica

import (
	"context"
	"fmt"

	"github.com/moby/moby/client"
)

// NewCompatibleDockerClient returns a Docker client that agrees on an API version with the server, and fails if the
// server does not answer.
func NewCompatibleDockerClient() (*client.Client, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("failed to create Docker client: %w", err)
	}
	if _, err := cli.ServerVersion(context.Background(), client.ServerVersionOptions{}); err != nil {
		cli.Close()
		return nil, fmt.Errorf("failed to get Docker server version: %w", err)
	}
	return cli, nil
}
