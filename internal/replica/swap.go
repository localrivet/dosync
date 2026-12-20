package replica

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A swap starts the new version beside the old one and shuts the old one down only when the new one is healthy:
//
//	pull -> start beside -> wait until healthy -> write the compose file -> drain -> stop the old one
//
// Until the new version is healthy the old one is not touched, and neither is the compose file. A version that
// does not download, start or get healthy is removed again and the old one carries on.
//
// A service asks for it with the label dosync.swap=true. Every other service is updated as before
// (UpdateDockerComposeAndRestart).
const (
	SwapLabel        = "dosync.swap"         // "true" turns it on
	SwapTimeoutLabel = "dosync.swap.timeout" // how long the new version may take to become healthy
	SwapDrainLabel   = "dosync.swap.drain"   // how long both run before the old one is told to stop

	defaultSwapTimeout = 2 * time.Minute
	defaultSwapDrain   = 10 * time.Second
)

// ErrUnhealthy means the new version ran but never became healthy. Trying the same version again will not help.
var ErrUnhealthy = errors.New("the new version did not become healthy")

// runDocker runs the Docker CLI and returns stdout. Tests replace it, and swapSleep.
var (
	runDocker = func(args ...string) (string, error) {
		cmd := exec.Command("docker", args...)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			return stdout.String(), fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return stdout.String(), nil
	}
	swapSleep = time.Sleep
)

// Swap describes one service that is updated by a swap.
type Swap struct {
	Service     string
	FilePath    string
	EnvFilePath string
	Verbose     bool
	Auth        *RegistryAuth
	// WriteTag records the new tag in the compose file. It is called once the new version is healthy.
	WriteTag func(tag string) error
}

// swapPlan is what the compose file says about the service.
type swapPlan struct {
	project        string
	repo           string // the image without its tag
	tag            string
	timeout, drain time.Duration
}

type copyOf struct {
	id, tag string
	running bool
}

// plan reads the resolved compose file and refuses a service that cannot run twice side by side. Nothing has been
// touched when it refuses.
func (s Swap) plan() (swapPlan, error) {
	p := swapPlan{timeout: defaultSwapTimeout, drain: defaultSwapDrain}
	no := func(format string, a ...any) (swapPlan, error) {
		return swapPlan{}, fmt.Errorf("cannot swap %s: %s", s.Service, fmt.Sprintf(format, a...))
	}
	if s.Service == "dosync" {
		return no("DOSync cannot run twice")
	}
	raw, err := os.ReadFile(s.FilePath)
	if err != nil {
		return p, err
	}
	// Inside DOSync's container the directory is /app, so the name Compose falls back to would be the wrong project.
	if p.project = topLevelName(raw); p.project == "" {
		return no("the compose file needs a top-level name:, the name of the running project")
	}
	out, err := runDocker(append(s.compose(p.project), "config", "--format", "json")...)
	if err != nil {
		return p, err
	}
	var file struct {
		Services map[string]struct {
			Image         string            `json:"image"`
			ContainerName string            `json:"container_name"`
			NetworkMode   string            `json:"network_mode"`
			Labels        map[string]string `json:"labels"`
			Ports         []struct {
				Published string `json:"published"`
			} `json:"ports"`
		} `json:"services"`
	}
	if err := json.Unmarshal([]byte(out), &file); err != nil {
		return p, fmt.Errorf("cannot read the resolved compose file: %w", err)
	}
	svc, ok := file.Services[s.Service]
	switch {
	case !ok:
		return no("it is not in the compose file")
	case svc.ContainerName != "":
		return no("container_name %q can only be used once; remove it", svc.ContainerName)
	case svc.NetworkMode == "host" || strings.HasPrefix(svc.NetworkMode, "container:") || strings.HasPrefix(svc.NetworkMode, "service:"):
		return no("network_mode %q shares its ports with the old version; use a network and a proxy", svc.NetworkMode)
	}
	for _, port := range svc.Ports {
		if port.Published != "" && port.Published != "0" {
			return no("port %s of the host can only be used once; publish it from a proxy in front instead", port.Published)
		}
	}
	for label, to := range map[string]*time.Duration{SwapTimeoutLabel: &p.timeout, SwapDrainLabel: &p.drain} {
		if v := svc.Labels[label]; v != "" {
			if *to, err = time.ParseDuration(v); err != nil || *to < 0 {
				return no("label %s: %q is not a duration like 30s", label, v)
			}
		}
	}
	p.repo, p.tag = splitImage(svc.Image)
	return p, nil
}

func (s Swap) compose(project string, extraFiles ...string) []string {
	args := []string{"compose", "-f", s.FilePath}
	for _, f := range extraFiles {
		args = append(args, "-f", f)
	}
	args = append(args, "--project-name", project)
	if s.EnvFilePath != "" {
		args = append(args, "--env-file", s.EnvFilePath)
	}
	return args
}

// copies lists the service's own containers, by the labels Compose puts on them. Names are not used: "app" is also
// part of "app_db".
func (s Swap) copies(project string) ([]copyOf, error) {
	out, err := runDocker("ps", "-a", "--no-trunc",
		"--filter", "label=com.docker.compose.project="+project,
		"--filter", "label=com.docker.compose.service="+s.Service,
		"--filter", "label=com.docker.compose.oneoff=False",
		"--format", "{{.ID}}")
	if err != nil {
		return nil, err
	}
	var all []copyOf
	for _, id := range strings.Fields(out) {
		// .Config.Image is the reference it was started with; docker ps shows a bare ID once the tag has moved.
		out, err := runDocker("inspect", "-f", "{{.State.Running}} {{.Config.Image}}", id)
		if err != nil {
			return nil, err
		}
		f := strings.Fields(out)
		if len(f) != 2 {
			return nil, fmt.Errorf("unexpected answer about container %s: %q", short(id), out)
		}
		_, tag := splitImage(f[1])
		all = append(all, copyOf{id: id, tag: tag, running: f[0] == "true"})
	}
	return all, nil
}

// Running reports whether any copy of the service runs.
func (s Swap) Running() (bool, error) {
	raw, err := os.ReadFile(s.FilePath)
	if err != nil {
		return false, err
	}
	all, err := s.copies(topLevelName(raw))
	if err != nil {
		return false, err
	}
	for _, c := range all {
		if c.running {
			return true, nil
		}
	}
	return false, nil
}

// Update brings the service to tag. It returns false if the service already runs it.
func (s Swap) Update(tag string) (bool, error) {
	p, err := s.plan()
	if err != nil {
		return false, err
	}
	old, err := s.finishInterrupted(p)
	if err != nil {
		return false, err
	}
	if len(old) == 0 {
		return false, fmt.Errorf("cannot swap %s: no copy of it is running", s.Service)
	}
	current := true
	for _, c := range old {
		current = current && c.running && c.tag == tag
	}
	if current {
		if p.tag != tag {
			return false, s.WriteTag(tag)
		}
		return false, nil
	}

	image := p.repo + ":" + tag
	if s.Auth != nil && s.Auth.Server != "" {
		if err := dockerLogin(s.Auth.Server, s.Auth.Username, s.Auth.Password, s.Verbose); err != nil {
			s.log("Warning: Docker authentication failed for %s: %v", s.Auth.Server, err) // the image may be public
		}
	}
	s.log("downloading %s; the old version keeps running", image)
	if _, err := runDocker("pull", "-q", image); err != nil {
		return false, fmt.Errorf("could not download the new version, the old one keeps running: %w", err)
	}

	// The tag comes from a second file, so the real one changes only once the new version has proved itself.
	override, err := writeOverride(s.Service, image)
	if err != nil {
		return false, err
	}
	defer os.Remove(override)
	s.log("starting %s beside the old version", tag)
	_, upErr := runDocker(append(s.compose(p.project, override), "up", "-d", "--no-deps", "--no-recreate",
		"--scale", s.Service+"="+strconv.Itoa(2*len(old)), s.Service)...)

	all, err := s.copies(p.project)
	if err != nil {
		return false, err // the next round clears up what was started
	}
	fresh := without(all, old)
	if upErr == nil && len(fresh) != len(old) {
		upErr = fmt.Errorf("expected %d new containers, found %d", len(old), len(fresh))
	}
	if upErr == nil {
		upErr = s.waitHealthy(fresh, p.timeout)
	}
	if upErr == nil {
		if err := s.WriteTag(tag); err != nil {
			upErr = fmt.Errorf("could not write the compose file: %w", err)
		}
	}
	if upErr != nil {
		s.remove(fresh)
		return false, fmt.Errorf("the old version keeps running: %w", upErr)
	}

	s.log("%s is healthy; the old version stops in %s", tag, p.drain)
	swapSleep(p.drain)
	s.remove(old)
	s.log("now running %s", tag)
	return true, nil
}

// finishInterrupted clears up after a DOSync that was stopped in the middle of a swap, and returns the copies that
// remain. The compose file decides: it names the new version from the moment that version was healthy. Copies of
// another version go, but only if a running copy of the right one is there.
func (s Swap) finishInterrupted(p swapPlan) ([]copyOf, error) {
	all, err := s.copies(p.project)
	if err != nil {
		return nil, err
	}
	var keep, other []copyOf
	right := false
	for _, c := range all {
		if c.tag == p.tag {
			keep = append(keep, c)
			right = right || c.running
		} else {
			other = append(other, c)
		}
	}
	if !right || len(other) == 0 {
		return all, nil
	}
	s.log("removing %d container(s) that an interrupted swap left behind", len(other))
	s.remove(other)
	return keep, nil
}

func (s Swap) waitHealthy(fresh []copyOf, timeout time.Duration) error {
	for waited := time.Duration(0); ; waited += time.Second {
		ready := 0
		for _, c := range fresh {
			out, err := runDocker("inspect", "-f",
				"{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}} {{.RestartCount}}", c.id)
			if err != nil {
				return err
			}
			f := strings.Fields(out)
			if len(f) != 3 {
				return fmt.Errorf("unexpected answer about container %s: %q", short(c.id), out)
			}
			switch {
			case f[0] != "running" && f[0] != "created" || f[2] != "0":
				return s.unhealthy(c, "it stopped by itself")
			case f[1] == "none":
				return fmt.Errorf("%w: the service has no healthcheck, so DOSync cannot tell when it is ready", ErrUnhealthy)
			case f[1] == "unhealthy":
				return s.unhealthy(c, "its healthcheck failed")
			case f[1] == "healthy":
				ready++
			}
		}
		if ready == len(fresh) {
			return nil
		}
		if waited >= timeout {
			return s.unhealthy(fresh[0], fmt.Sprintf("not healthy after %s (label %s)", timeout, SwapTimeoutLabel))
		}
		swapSleep(time.Second)
	}
}

// unhealthy keeps the last lines the container wrote, because the container is about to go.
func (s Swap) unhealthy(c copyOf, why string) error {
	out, err := exec.Command("docker", "logs", "--tail", "20", c.id).CombinedOutput()
	if err == nil && len(out) > 0 {
		s.log("last lines of the failed version:\n%s", out)
	}
	return fmt.Errorf("%w: %s", ErrUnhealthy, why)
}

// remove stops containers the polite way, so a request in progress can finish within stop_grace_period.
func (s Swap) remove(list []copyOf) {
	for _, c := range list {
		if _, err := runDocker("stop", c.id); err != nil {
			s.log("Warning: %v", err)
		}
		if _, err := runDocker("rm", "-f", c.id); err != nil {
			s.log("Warning: %v", err) // finishInterrupted tries again next round
		}
	}
}

func (s Swap) log(format string, a ...any) {
	fmt.Printf("SWAP %s: %s\n", s.Service, fmt.Sprintf(format, a...))
}

func writeOverride(service, image string) (string, error) {
	f, err := os.CreateTemp("", "dosync-swap-*.yaml")
	if err != nil {
		return "", err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "services:\n  %q:\n    image: %q\n", service, image)
	return f.Name(), err
}

func without(all, old []copyOf) []copyOf {
	var rest []copyOf
	for _, c := range all {
		if !has(old, c.id) {
			rest = append(rest, c)
		}
	}
	return rest
}

func has(list []copyOf, id string) bool {
	for _, c := range list {
		if c.id == id {
			return true
		}
	}
	return false
}

// splitImage splits registry:5000/repo:tag into registry:5000/repo and tag.
func splitImage(image string) (repo, tag string) {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[:i], image[i+1:]
	}
	return image, "latest"
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// topLevelName returns the compose file's name: field, or "".
func topLevelName(compose []byte) string {
	if m := topLevelNameRe.FindSubmatch(compose); m != nil {
		return string(m[1])
	}
	return ""
}

var topLevelNameRe = regexp.MustCompile(`(?m)^name:\s*["']?([a-zA-Z0-9_-]+)["']?\s*(?:#.*)?$`)
