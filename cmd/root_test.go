package cmd

import (
	"os"
	"testing"
)

func TestFindDockerLoginLeavesSettingsAlone(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "")
	t.Setenv("HOME", "/somewhere")
	findDockerLogin()
	if got := os.Getenv("DOCKER_CONFIG"); got != "" {
		t.Errorf("HOME is set, DOCKER_CONFIG became %q", got)
	}
	t.Setenv("HOME", "")
	t.Setenv("DOCKER_CONFIG", "/mine")
	findDockerLogin()
	if got := os.Getenv("DOCKER_CONFIG"); got != "/mine" {
		t.Errorf("DOCKER_CONFIG became %q", got)
	}
	if os.Getenv("HOME") != "" {
		t.Error("HOME was set")
	}
}
