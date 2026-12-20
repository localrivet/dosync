package replica

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// A swap starts the new version beside the old one and shuts the old one down only when the new one has proved itself:
//
//	check -> pull -> start beside -> healthy -> drain -> still healthy? -> write the compose file -> stop the old one
//
// Until the last step the old version is not touched. A version that does not download, start, or become and stay
// healthy is removed again and the old one carries on.
//
// A service asks for it with the label dosync.swap=true. Every other service is updated as before
// (UpdateDockerComposeAndRestart). It needs a healthcheck, and a proxy in front that checks health itself and looks
// the service up again when containers change: by name, Docker already sends requests to a copy that is still starting.
const (
	SwapLabel        = "dosync.swap"                // "true" turns it on
	SwapTimeoutLabel = "dosync.swap.timeout"        // how long the new version may take to become healthy
	SwapDrainLabel   = "dosync.swap.drain"          // how long both run before the old one is told to stop
	SwapSharedLabel  = "dosync.swap.shared-volumes" // "true": two copies may write to the same volumes

	defaultSwapTimeout = 2 * time.Minute
	defaultSwapDrain   = 10 * time.Second
)

var (
	// ErrUnhealthy means the new version was started but did not become and stay healthy.
	ErrUnhealthy = errors.New("the new version is not healthy")
	// ErrKnownBad means this version was unhealthy before, with the same settings. It is not started again.
	ErrKnownBad = errors.New("this version was not healthy before; waiting for a newer version, a change to the service in the compose file, or a restart of DOSync")
	// ErrStarting means an earlier round left a copy that is still starting. The next round decides.
	ErrStarting = errors.New("a copy is still starting; looking again next round")
)

// Tests replace these.
var (
	runDocker = dockerCLI
	swapSleep = time.Sleep
	swapNow   = time.Now
)

// knownBad remembers, per project and service, the version and settings that were unhealthy.
var knownBad = map[string]string{}

// dockerCLI runs the Docker CLI and returns stdout. Every command has a limit, so one that hangs cannot stop the
// updates of all services. "docker stop" ends by itself after the container's stop_grace_period.
func dockerCLI(args ...string) (string, error) {
	limit := time.Minute
	switch {
	case args[0] == "pull", args[0] == "stop", args[0] == "compose" && contains(args, "up"):
		limit = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if args[0] == "logs" {
		cmd.Stderr = &stdout
	}
	err := cmd.Run()
	if ctx.Err() != nil {
		err = fmt.Errorf("no answer within %s", limit)
	}
	if err != nil {
		return stdout.String(), fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// Swap describes one service that is updated by a swap.
type Swap struct {
	Service     string
	FilePath    string
	EnvFilePath string
	Verbose     bool
	Auth        *RegistryAuth
	// EditTag changes the service's image tag in the given compose file. The swap checks what it did.
	EditTag func(filePath, tag string) error
}

type resolvedFile struct {
	Services map[string]json.RawMessage `json:"services"`
	Networks map[string]struct {
		Name string `json:"name"`
	} `json:"networks"`
}

type resolvedService struct {
	Image         string            `json:"image"`
	Platform      string            `json:"platform"`
	ContainerName string            `json:"container_name"`
	NetworkMode   string            `json:"network_mode"`
	MacAddress    string            `json:"mac_address"`
	VolumesFrom   []string          `json:"volumes_from"`
	Labels        map[string]string `json:"labels"`
	Scale         *int              `json:"scale"`
	Deploy        struct {
		Mode     string `json:"mode"`
		Replicas *int   `json:"replicas"`
	} `json:"deploy"`
	Ports []struct {
		Published string `json:"published"`
	} `json:"ports"`
	Networks map[string]*struct {
		IPv4 string `json:"ipv4_address"`
		IPv6 string `json:"ipv6_address"`
		MAC  string `json:"mac_address"`
	} `json:"networks"`
	Volumes []struct {
		Type     string `json:"type"`
		Source   string `json:"source"`
		Target   string `json:"target"`
		ReadOnly bool   `json:"read_only"`
	} `json:"volumes"`
}

// plan is what the resolved compose file says about the service.
type plan struct {
	resolvedService
	project, repo, tag string
	copies             int
	timeout, drain     time.Duration
	networks           map[string]string // key in the file -> name in Docker
	settings           string            // changes when anything about the service changes
}

type copyOf struct {
	id, tag, status, health string
	restarted               bool
}

// alive: the container runs, or Docker is about to run it again.
func (c copyOf) alive() bool {
	return c.status == "running" || c.status == "restarting" || c.status == "paused"
}

// good: it serves, as far as Docker can tell.
func (c copyOf) good() bool {
	return c.status == "running" && (c.health == "healthy" || c.health == "none")
}

func (c copyOf) starting() bool {
	return c.status == "running" && c.health == "starting"
}

// Running reports whether any copy of the service runs. An error means it could not be found out.
func (s Swap) Running() (bool, error) {
	project, err := s.project()
	if err != nil {
		return false, err
	}
	all, err := s.list(project)
	return count(all, copyOf.alive) > 0, err
}

// Settle clears up after a swap that was interrupted, and must succeed before anything else is done. The compose
// file names the version that should run; another version goes only if a copy of the right one serves.
func (s Swap) Settle() error {
	p, err := s.plan()
	if err != nil {
		return err
	}
	all, err := s.list(p.project)
	if err != nil {
		return err
	}
	var right, other []copyOf
	for _, c := range all {
		if c.tag == p.tag {
			right = append(right, c)
		} else {
			other = append(other, c)
		}
	}
	if count(all, copyOf.good) == 0 && count(right, copyOf.alive) == 0 {
		for _, c := range right {
			s.log("nothing serves; starting the stopped copy of %s", p.tag)
			if _, err := runDocker("start", c.id); err != nil {
				s.log("Warning: %v", err)
			}
		}
		return nil
	}
	switch {
	case len(other) == 0:
		return nil
	case count(right, copyOf.good) > 0:
		s.log("removing %d container(s) of another version that an earlier round left behind", len(other))
		return s.remove(other)
	case count(right, func(c copyOf) bool { return c.starting() && !c.restarted }) > 0:
		return ErrStarting // one that crashes and comes back is "starting" for ever, so it is not waited for
	case count(right, copyOf.alive) > 0 && count(other, copyOf.good) > 0:
		s.log("%s from the compose file is not healthy, another version is; keeping that one", p.tag)
		return s.remove(right)
	}
	return nil // nothing serves for certain, so nothing is removed
}

// Update brings the service to tag. It returns false if the service already runs it. Call Settle first.
func (s Swap) Update(tag string) (bool, error) {
	p, err := s.plan()
	if err != nil {
		return false, err
	}
	old, err := s.list(p.project)
	if err != nil {
		return false, err
	}
	if n := count(old, copyOf.alive); n > 0 && n == count(old, func(c copyOf) bool { return c.alive() && c.tag == tag }) {
		switch {
		case p.tag == tag:
			return false, nil
		case count(old, copyOf.good) > 0:
			return false, s.writeTag(p, tag)
		case count(old, copyOf.starting) > 0:
			return false, ErrStarting
		}
		// It runs, but it never proved itself: left over from a swap that was interrupted.
	}
	if knownBad[p.project+"/"+s.Service] == tag+p.settings {
		return false, ErrKnownBad
	}

	// Everything that can be refused is refused here, before anything has started.
	if err := s.canRunTwice(p, old); err != nil {
		return false, err
	}
	if err := s.trialEdit(p, tag); err != nil {
		return false, err
	}
	image := p.repo + ":" + tag
	if s.Auth != nil && s.Auth.Server != "" {
		if err := dockerLogin(s.Auth.Server, s.Auth.Username, s.Auth.Password, s.Verbose); err != nil {
			s.log("Warning: Docker authentication failed for %s: %v", s.Auth.Server, err) // the image may be public
		}
	}
	s.log("downloading %s; the old version keeps running", image)
	pull := []string{"pull", "-q", image}
	if p.Platform != "" {
		pull = []string{"pull", "-q", "--platform", p.Platform, image}
	}
	if _, err := runDocker(pull...); err != nil {
		return false, fmt.Errorf("could not download the new version: %w", err)
	}

	// The download can take minutes. Look again: someone may have edited the file or recreated the container.
	if p, err = s.plan(); err != nil {
		return false, err
	}
	if p.repo+":"+tag != image {
		return false, errors.New("the image in the compose file changed during the download")
	}
	if old, err = s.list(p.project); err != nil {
		return false, err
	}
	if count(old, copyOf.alive) == 0 {
		return s.startFirst(p, tag)
	}
	if err := s.canRunTwice(p, old); err != nil {
		return false, err
	}
	if old, err = s.removeDead(old); err != nil {
		return false, err
	}

	fresh, err := s.startBeside(p, old, tag)
	if err == nil {
		err = s.waitHealthy(fresh, p.timeout)
	}
	if err == nil {
		s.log("%s is healthy; the old version stops in %s", tag, p.drain)
		swapSleep(p.drain)
		if err = s.stillHealthy(p.project, fresh); err == nil {
			err = s.writeTag(p, tag)
		}
	}
	if err != nil {
		if errors.Is(err, ErrUnhealthy) {
			knownBad[p.project+"/"+s.Service] = tag + p.settings
		}
		if rmErr := s.remove(fresh); rmErr != nil {
			s.log("Warning: the new version could not be removed, trying again next round: %v", rmErr)
		}
		return false, fmt.Errorf("%w (%s)", err, s.oldState(p.project, old))
	}
	delete(knownBad, p.project+"/"+s.Service)
	if err := s.remove(old); err != nil {
		s.log("Warning: the old version could not be removed, trying again next round: %v", err)
	}
	s.log("now running %s", tag)
	return true, nil
}

// swapDependency looks for the copies of a service that has the swap label. One healthy copy is enough.
func swapDependency(service, project string) (found, healthy bool, status string) {
	out, err := runDocker("ps", "-q", "--no-trunc",
		"--filter", "label="+SwapLabel,
		"--filter", "label=com.docker.compose.project="+project,
		"--filter", "label=com.docker.compose.service="+service)
	if err != nil {
		return false, false, ""
	}
	for _, id := range strings.Fields(out) {
		c, err := Swap{Service: service}.state(id)
		if err != nil {
			continue
		}
		if c.good() {
			return true, true, c.health
		}
		found, status = true, c.status+" "+c.health
	}
	return found, false, status
}

func (s Swap) project() (string, error) {
	raw, err := os.ReadFile(s.FilePath)
	if err != nil {
		return "", err
	}
	// Inside DOSync's container the directory is /app, so the name Compose falls back to would be the wrong project.
	if m := topLevelNameRe.FindSubmatch(raw); m != nil {
		return string(m[1]), nil
	}
	return "", s.refuse("the compose file needs a top-level name: with the name of the running project")
}

var topLevelNameRe = regexp.MustCompile(`(?m)^name:[ \t]*["']?([a-z0-9][a-z0-9_-]*)["']?[ \t\r]*(?:#.*)?$`)

func (s Swap) refuse(format string, a ...any) error {
	return fmt.Errorf("cannot swap %s: %s", s.Service, fmt.Sprintf(format, a...))
}

func (s Swap) plan() (plan, error) {
	if s.Service == "dosync" {
		return plan{}, s.refuse("DOSync cannot run twice")
	}
	project, err := s.project()
	if err != nil {
		return plan{}, err
	}
	file, err := s.resolve(project, s.FilePath)
	if err != nil {
		return plan{}, err
	}
	raw, ok := file.Services[s.Service]
	if !ok {
		return plan{}, s.refuse("it is not in the compose file")
	}
	p := plan{project: project, copies: 1, timeout: defaultSwapTimeout, drain: defaultSwapDrain, networks: map[string]string{}}
	if err := json.Unmarshal(raw, &p.resolvedService); err != nil {
		return plan{}, fmt.Errorf("cannot read %s in the resolved compose file: %w", s.Service, err)
	}
	p.settings = fmt.Sprintf(" %x", sha256.Sum256(raw))
	if p.repo, p.tag, ok = splitImage(p.Image); !ok {
		return plan{}, s.refuse("image %q must have a tag and no digest", p.Image)
	}
	if p.Scale != nil {
		p.copies = *p.Scale
	}
	if p.Deploy.Replicas != nil {
		p.copies = *p.Deploy.Replicas
	}
	if p.copies < 1 || p.Deploy.Mode != "" && p.Deploy.Mode != "replicated" {
		return plan{}, s.refuse("it must run at least one copy in the normal mode")
	}
	for label, v := range p.Labels {
		if strings.HasPrefix(label, SwapLabel) { // - dosync.swap="true" in a list keeps its quotes
			p.Labels[label] = strings.Trim(v, `"`)
		}
	}
	for label, to := range map[string]*time.Duration{SwapTimeoutLabel: &p.timeout, SwapDrainLabel: &p.drain} {
		if v := p.Labels[label]; v != "" {
			if *to, err = time.ParseDuration(v); err != nil || *to < 0 {
				return plan{}, s.refuse("label %s: %q is not a duration like 30s", label, v)
			}
		}
	}
	for key := range p.Networks {
		if file.Networks[key].Name == "" {
			return plan{}, s.refuse("the name of network %s is not known", key)
		}
	}
	// All of them: Compose also looks at the networks of the services this one depends on.
	for key, n := range file.Networks {
		if n.Name != "" {
			p.networks[key] = n.Name
		}
	}
	return p, nil
}

// canRunTwice refuses a service of which two copies get in each other's way.
func (s Swap) canRunTwice(p plan, old []copyOf) error {
	if p.ContainerName != "" {
		return s.refuse("container_name %q can only be used once; remove it", p.ContainerName)
	}
	if p.NetworkMode != "" && p.NetworkMode != "bridge" {
		return s.refuse("network_mode %q shares its ports with the old version; use a network and a proxy", p.NetworkMode)
	}
	for _, port := range p.Ports {
		if port.Published != "" && port.Published != "0" {
			return s.refuse("port %s of the host can only be used once; publish it from a proxy in front instead", port.Published)
		}
	}
	if p.MacAddress != "" {
		return s.refuse("its mac_address can only be used once")
	}
	for name, n := range p.Networks {
		if n != nil && n.IPv4+n.IPv6+n.MAC != "" {
			return s.refuse("its fixed address in network %s can only be used once", name)
		}
	}
	if len(p.VolumesFrom) > 0 && p.Labels[SwapSharedLabel] != "true" {
		return s.refuse("two copies would share the volumes of %s; set %s=true if the app is made for that", p.VolumesFrom[0], SwapSharedLabel)
	}
	for _, v := range p.Volumes {
		if v.Type == "tmpfs" || v.ReadOnly || p.Labels[SwapSharedLabel] == "true" {
			continue
		}
		return s.refuse("two copies would write to %s at the same time, which destroys a database. Mount it read-only, "+
			"or set %s=true if the app is made for that", v.Target, SwapSharedLabel)
	}
	for _, c := range old {
		if !c.alive() {
			continue
		}
		var mounts []struct{ Type, Name, Destination string }
		if err := inspectJSON(c.id, "{{json .Mounts}}", &mounts); err != nil {
			return err
		}
		for _, m := range mounts {
			if m.Type == "volume" && anonymousRe.MatchString(m.Name) {
				return s.refuse("its data in %s is in a volume without a name, which the new version would not get; give it a name", m.Destination)
			}
		}
		// Traefik drops a router that two containers define differently, and then nobody gets an answer.
		var labels map[string]string
		if err := inspectJSON(c.id, "{{json .Config.Labels}}", &labels); err != nil {
			return err
		}
		if !sameTraefik(labels, p.Labels) {
			return s.refuse("its traefik labels differ from the compose file. Apply them first with: docker compose up -d %s. "+
				"If a label comes from the image, repeat it in the compose file", s.Service)
		}
	}
	return nil
}

var anonymousRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func sameTraefik(a, b map[string]string) bool {
	for _, pair := range [][2]map[string]string{{a, b}, {b, a}} {
		for k, v := range pair[0] {
			if other, ok := pair[1][k]; strings.HasPrefix(k, "traefik.") && (!ok || other != v) {
				return false
			}
		}
	}
	return true
}

func inspectJSON(id, format string, to any) error {
	out, err := runDocker("inspect", "-f", format, id)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(out), to); err != nil {
		return fmt.Errorf("unexpected answer about container %s: %w", short(id), err)
	}
	return nil
}

func (s Swap) compose(project string, files ...string) []string {
	args := []string{"compose"}
	for _, f := range files {
		args = append(args, "-f", f)
	}
	args = append(args, "--project-name", project)
	if s.EnvFilePath != "" {
		args = append(args, "--env-file", s.EnvFilePath)
	}
	return args
}

func (s Swap) resolve(project string, files ...string) (resolvedFile, error) {
	var file resolvedFile
	out, err := runDocker(append(s.compose(project, files...), "config", "--format", "json")...)
	if err != nil {
		return file, fmt.Errorf("the compose file cannot be read from inside DOSync; every env_file in it must be mounted there too: %w", err)
	}
	// Compose doubles every $ in its answer.
	if err := json.Unmarshal([]byte(strings.ReplaceAll(out, "$$", "$")), &file); err != nil {
		return file, fmt.Errorf("cannot read the resolved compose file: %w", err)
	}
	return file, nil
}

// list finds the service's own containers by the labels Compose puts on them. Names are not used: "app" is also part
// of "app_db".
func (s Swap) list(project string) ([]copyOf, error) {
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
		c, err := s.state(id)
		if err != nil {
			return nil, err
		}
		all = append(all, c)
	}
	return all, nil
}

// removeDead removes copies that do not run: Compose would start them again together with the new version.
func (s Swap) removeDead(all []copyOf) ([]copyOf, error) {
	var alive, dead []copyOf
	for _, c := range all {
		if c.alive() {
			alive = append(alive, c)
		} else {
			dead = append(dead, c)
		}
	}
	return alive, s.remove(dead)
}

// startFirst is for a service of which nothing runs, so there is nothing to protect.
func (s Swap) startFirst(p plan, tag string) (bool, error) {
	s.log("no copy is running; starting %s", tag)
	override, err := s.writeOverride(p, tag)
	if err != nil {
		return false, err
	}
	defer os.Remove(override)
	if err := s.writeTag(p, tag); err != nil {
		return false, err
	}
	_, err = runDocker(append(s.compose(p.project, s.FilePath, override), "up", "-d", "--no-deps", s.Service)...)
	return err == nil, err
}

// startBeside starts the new copies and returns them, also when something went wrong after some had started.
func (s Swap) startBeside(p plan, old []copyOf, tag string) ([]copyOf, error) {
	override, err := s.writeOverride(p, tag)
	if err != nil {
		return nil, err
	}
	defer os.Remove(override)
	s.log("starting %s beside the old version", tag)
	_, upErr := runDocker(append(s.compose(p.project, s.FilePath, override), "up", "-d", "--no-deps", "--no-recreate",
		"--scale", fmt.Sprintf("%s=%d", s.Service, len(old)+p.copies), s.Service)...)
	all, err := s.list(p.project)
	if err != nil {
		return nil, errors.Join(upErr, err) // Settle clears up what was started
	}
	was := map[string]bool{}
	for _, c := range old {
		was[c.id] = true
	}
	var fresh []copyOf
	for _, c := range all {
		// Only what is new AND of the new version is ours. Someone else may have recreated the old one meanwhile.
		if !was[c.id] && c.tag == tag {
			fresh = append(fresh, c)
		}
	}
	if upErr == nil && len(fresh) != p.copies {
		upErr = fmt.Errorf("expected %d new container(s), found %d", p.copies, len(fresh))
	}
	return fresh, upErr
}

// writeOverride writes the second compose file for the start: the new tag, so that the real file changes only at the
// end, and the networks as they are. If a network's settings were edited, Compose would otherwise stop the old
// version to create the network anew.
func (s Swap) writeOverride(p plan, tag string) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "services:\n  %q:\n    image: %q\n", s.Service, p.repo+":"+tag)
	existing := ""
	for key, name := range p.networks {
		out, err := runDocker("network", "ls", "--filter", "name="+name, "--format", "{{.Name}}")
		if err != nil {
			return "", err
		}
		if contains(strings.Fields(out), name) {
			existing += fmt.Sprintf("  %q: !override\n    external: true\n    name: %q\n", key, name)
		}
	}
	if existing != "" {
		b.WriteString("networks:\n" + existing)
	}
	f, err := os.CreateTemp("", "dosync-swap-*.yaml")
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(b.String())
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (s Swap) waitHealthy(fresh []copyOf, timeout time.Duration) error {
	ids := map[string]bool{}
	for _, c := range fresh {
		ids[c.id] = true
	}
	for start := swapNow(); ; swapSleep(time.Second) {
		ready := 0
		for id := range ids {
			c, err := s.state(id)
			switch {
			case err != nil:
				return err
			case c.status != "running" && c.status != "created" || c.restarted:
				return s.unhealthy(id, "it stopped by itself")
			case c.health == "none":
				return s.unhealthy(id, "it has no healthcheck, so DOSync cannot tell when it is ready")
			case c.health == "unhealthy":
				return s.unhealthy(id, "its healthcheck failed")
			case c.health == "healthy":
				ready++
			}
		}
		if ready == len(ids) {
			return nil
		}
		if swapNow().Sub(start) >= timeout {
			return s.unhealthy(fresh[0].id, fmt.Sprintf("it was not ready after %s (label %s)", timeout, SwapTimeoutLabel))
		}
	}
}

// stillHealthy is the last look before the old version goes.
func (s Swap) stillHealthy(project string, fresh []copyOf) error {
	all, err := s.list(project)
	if err != nil {
		return err
	}
	now := map[string]copyOf{}
	for _, c := range all {
		now[c.id] = c
	}
	for _, c := range fresh {
		if n := now[c.id]; n.status != "running" || n.health != "healthy" || n.restarted {
			return s.unhealthy(c.id, "it failed while both versions were running")
		}
	}
	return nil
}

func (s Swap) state(id string) (copyOf, error) {
	// .Config.Image is the reference it was started with; docker ps shows a bare ID once the tag has moved.
	out, err := runDocker("inspect", "-f",
		"{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}} {{.RestartCount}} {{.Config.Image}}", id)
	if err != nil {
		return copyOf{}, err
	}
	f := strings.Fields(out)
	if len(f) != 4 {
		return copyOf{}, fmt.Errorf("unexpected answer about container %s: %q", short(id), out)
	}
	_, tag, _ := splitImage(f[3])
	return copyOf{id: id, status: f[0], health: f[1], restarted: f[2] != "0", tag: tag}, nil
}

// unhealthy shows the last lines the container wrote, because the container is about to go.
func (s Swap) unhealthy(id, why string) error {
	if out, err := runDocker("logs", "--tail", "20", id); err == nil && out != "" {
		s.log("last lines of the failed version:\n%s", out)
	}
	return fmt.Errorf("%w: %s", ErrUnhealthy, why)
}

// oldState says what is true about the old version after a failure, and starts what stopped.
func (s Swap) oldState(project string, old []copyOf) string {
	all, err := s.list(project)
	if err != nil {
		return "the state of the old version is not known: " + err.Error()
	}
	now := map[string]copyOf{}
	for _, c := range all {
		now[c.id] = c
	}
	alive := 0
	for _, c := range old {
		n, ok := now[c.id]
		if ok && !n.alive() {
			if _, err := runDocker("start", c.id); err != nil {
				s.log("Warning: the old version had stopped and does not start: %v", err)
				continue
			}
			s.log("Warning: the old version had stopped; started it again")
			ok = true
		}
		if ok {
			alive++
		}
	}
	if alive == 0 {
		return "WARNING: the old version is not running either"
	}
	return "the old version keeps running"
}

// remove stops containers the polite way, so a request in progress can finish within stop_grace_period.
func (s Swap) remove(list []copyOf) error {
	var all error
	for _, c := range list {
		if c.alive() {
			if _, err := runDocker("stop", c.id); err != nil {
				s.log("Warning: %v", err)
			}
		}
		if _, err := runDocker("rm", "-f", c.id); err != nil {
			all = errors.Join(all, err)
		}
	}
	return all
}

// trialEdit changes the tag in a copy of the compose file and lets Compose read it. A file that DOSync cannot edit
// correctly is found out before the new version starts, and without risk to the real one.
func (s Swap) trialEdit(p plan, tag string) error {
	raw, err := os.ReadFile(s.FilePath)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.FilePath), ".dosync-swap-*.yaml") // same folder: paths in it are relative
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); errors.Join(err, f.Close()) != nil {
		return fmt.Errorf("cannot write a copy of the compose file: %w", err)
	}
	before, err := s.resolve(p.project, s.FilePath)
	if err != nil {
		return err
	}
	if err := s.EditTag(f.Name(), tag); err != nil {
		return s.refuse("its tag cannot be changed in the compose file (the image: line must come before any indented "+
			"block of the service): %v", err)
	}
	return s.checkEdit(p, tag, before, f.Name())
}

// checkEdit makes sure the edited file says the new tag for this service and the same as before for every other.
func (s Swap) checkEdit(p plan, tag string, before resolvedFile, edited string) error {
	after, err := s.resolve(p.project, edited)
	if err != nil {
		return s.refuse("the compose file cannot be read after changing the tag; write image: as plain repository:tag: %v", err)
	}
	if len(after.Services) != len(before.Services) {
		return s.refuse("changing the tag changes the list of services")
	}
	for name := range before.Services {
		var b, a struct {
			Image string `json:"image"`
		}
		if err := errors.Join(json.Unmarshal(before.Services[name], &b), json.Unmarshal(after.Services[name], &a)); err != nil {
			return err
		}
		want := b.Image
		if name == s.Service {
			want = p.repo + ":" + tag
		}
		if a.Image != want {
			return s.refuse("changing the tag in the compose file gives %s the image %q instead of %q; write image: as plain repository:tag", name, a.Image, want)
		}
	}
	return nil
}

// writeTag records the new tag in the real compose file, and puts the file back if that did not work out.
func (s Swap) writeTag(p plan, tag string) error {
	before, err := s.resolve(p.project, s.FilePath)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(s.FilePath)
	if err != nil {
		return err
	}
	backup := filepath.Join(filepath.Dir(s.FilePath), "docker-compose.backup.yml") // the ordinary update's backup
	if err := os.WriteFile(backup, raw, 0o644); err != nil {
		s.log("Warning: could not write %s: %v", backup, err)
	}
	if err = s.EditTag(s.FilePath, tag); err == nil {
		err = s.checkEdit(p, tag, before, s.FilePath)
	}
	if err != nil {
		// In place, not by renaming: the file is mounted into DOSync's container.
		return errors.Join(err, os.WriteFile(s.FilePath, raw, 0o644))
	}
	return nil
}

func (s Swap) log(format string, a ...any) {
	fmt.Printf("SWAP %s: %s\n", s.Service, fmt.Sprintf(format, a...))
}

func count(list []copyOf, is func(copyOf) bool) int {
	n := 0
	for _, c := range list {
		if is(c) {
			n++
		}
	}
	return n
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// splitImage splits registry:5000/repo:tag into registry:5000/repo and tag. ok is false without a tag or with a digest.
func splitImage(image string) (repo, tag string, ok bool) {
	repo, _, digest := strings.Cut(image, "@")
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		return repo[:i], repo[i+1:], !digest
	}
	return repo, "latest", false
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
