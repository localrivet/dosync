package replica

import (
	"context"
	"fmt"

	"github.com/moby/moby/client"
)

// NewCompatibleDockerClient returns a Docker client that agrees on an API version with the server, and fails if the
// server does not answer.
func NewCompatibleDockerClient() (*client.Client, error) {
	cli, firstErr := askVersion()
	if firstErr == nil {
		return cli, nil
	}
	// The client learns the server's version from /_ping, which some socket proxies block. Ask with fixed versions
	// then, and use the one the server gives.
	for _, version := range []string{"1.50", "1.47"} {
		cli, err := askVersion(client.WithAPIVersion(version))
		if err != nil {
			continue
		}
		server, err := cli.ServerVersion(context.Background(), client.ServerVersionOptions{})
		cli.Close()
		if err == nil {
			return askVersion(client.WithAPIVersion(server.APIVersion))
		}
	}
	return nil, firstErr
}

func askVersion(opts ...client.Opt) (*client.Client, error) {
	cli, err := client.New(append([]client.Opt{client.FromEnv}, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("failed to create Docker client: %w", err)
	}
	if _, err := cli.ServerVersion(context.Background(), client.ServerVersionOptions{}); err != nil {
		cli.Close()
		return nil, fmt.Errorf("failed to get Docker server version: %w", err)
	}
	return cli, nil
}
