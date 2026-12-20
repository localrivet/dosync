package replica

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// fakeDocker behaves like the Docker CLI and Compose for one project, and writes down what happened in order.
// It reads the compose files it is given, so a file that was edited badly fails here as it does in Compose.
type fakeDocker struct {
	t          *testing.T
	file       string
	containers []*fakeContainer
	next       int
	events     []string
	fail       map[string]error  // by subcommand: pull, up, stop, rm, ps, config
	on         map[string]func() // runs inside a subcommand, or after "write"
	health     func(c *fakeContainer)
	networks   string // what docker network ls finds
	drifted    bool   // the network's settings were edited
	short      bool   // "up" starts nothing
	now        time.Time
	upArgs     string
	pullArgs   string
}

type fakeContainer struct {
	id, service, tag, status, health string
	restarts, checks                 int
	mounts                           string
	labels                           map[string]string
}

const swapCompose = `name: shop
services:
  app:
    image: registry:5000/shop/app:v1
    EXTRA
  app_db:
    image: postgres:16
    container_name: shop_db
`

func newFake(t *testing.T, extra string) (*fakeDocker, Swap) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	f := &fakeDocker{t: t, file: filepath.Join(dir, "compose.yaml"), next: 1, networks: "shop_default\nshop_back",
		fail: map[string]error{}, on: map[string]func(){}, now: time.Unix(0, 0)}
	f.health = func(c *fakeContainer) {
		if c.checks >= 3 {
			c.health = "healthy"
		}
	}
	f.write(strings.Replace(swapCompose, "EXTRA", extra, 1))
	f.add("app", "v1", "healthy")
	f.add("app_db", "16", "healthy")
	oldRun, oldSleep, oldNow, oldBad := runDocker, swapSleep, swapNow, knownBad
	runDocker, knownBad = f.run, map[string]string{}
	swapNow = func() time.Time { return f.now }
	swapSleep = func(d time.Duration) {
		f.now = f.now.Add(d)
		if d != time.Second {
			f.event("drain %s", d)
			f.hook("drain")
		}
	}
	t.Cleanup(func() { runDocker, swapSleep, swapNow, knownBad = oldRun, oldSleep, oldNow, oldBad })
	s := Swap{Service: "app", FilePath: f.file}
	s.EditTag = func(file, tag string) error {
		raw, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if file == f.file {
			f.event("write %s", tag)
		}
		return os.WriteFile(file, regexp.MustCompile(`shop/app:\w+`).ReplaceAll(raw, []byte("shop/app:"+tag)), 0o644)
	}
	return f, s
}

func (f *fakeDocker) write(content string) {
	if err := os.WriteFile(f.file, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeDocker) read() string {
	raw, err := os.ReadFile(f.file)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(raw)
}

func (f *fakeDocker) event(format string, a ...any) {
	f.events = append(f.events, fmt.Sprintf(format, a...))
}

func (f *fakeDocker) hook(name string) {
	if h := f.on[name]; h != nil {
		delete(f.on, name)
		h()
	}
}

func (f *fakeDocker) add(service, tag, health string) *fakeContainer {
	c := &fakeContainer{id: fmt.Sprintf("c%d", f.next), service: service, tag: tag, status: "running", health: health, mounts: "[]"}
	f.next++
	f.containers = append(f.containers, c)
	return c
}

func (f *fakeDocker) tags(service string) string {
	var tags []string
	for _, c := range f.containers {
		if c.service == service && c.status == "running" {
			tags = append(tags, c.tag)
		}
	}
	return strings.Join(tags, " ")
}

func (f *fakeDocker) find(id string) *fakeContainer {
	for _, c := range f.containers {
		if c.id == id {
			return c
		}
	}
	return nil
}

// resolve is "docker compose config --format json" for the parts that matter here.
func (f *fakeDocker) resolve(file string) (string, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return "", err
	}
	for _, v := range doc["services"].(map[string]any) {
		svc := v.(map[string]any)
		if svc["networks"] == nil && svc["network_mode"] == nil {
			svc["networks"] = map[string]any{"default": nil}
		}
	}
	doc["networks"] = map[string]any{"default": map[string]any{"name": "shop_default"}, "back": map[string]any{"name": "shop_back"}}
	out, err := json.Marshal(doc)
	return strings.ReplaceAll(string(out), "$", "$$"), err // as Compose does
}

func (f *fakeDocker) run(args ...string) (string, error) {
	f.t.Helper()
	line := strings.Join(args, " ") + " "
	cmd := args[0]
	if cmd == "compose" {
		cmd = "config"
		if contains(args, "up") {
			cmd = "up"
		}
	}
	defer f.hook(cmd)
	gone := errors.New("no such container")
	switch cmd {
	case "config":
		if f.fail["config"] != nil {
			return "", f.fail["config"]
		}
		return f.resolve(args[2])
	case "up":
		f.upArgs = line
		for _, want := range []string{"--no-deps", "--project-name shop", "-f " + f.file} {
			if !strings.Contains(line, want) {
				f.t.Errorf("up without %q: %s", want, line)
			}
		}
		if args[len(args)-1] != "app" {
			f.t.Errorf("up touches something else than the service: %s", line)
		}
		image := regexp.MustCompile(`shop/app:(\w+)`)
		if !strings.Contains(line, "--no-recreate") { // the ordinary start, when nothing runs
			f.event("up %s", image.FindStringSubmatch(f.read())[1])
			f.add("app", image.FindStringSubmatch(f.read())[1], "starting")
			return "", f.fail["up"]
		}
		override, err := os.ReadFile(args[4])
		if err != nil {
			f.t.Fatal(err)
		}
		if err := yaml.Unmarshal([]byte(strings.ReplaceAll(string(override), "!override", "")), &map[string]any{}); err != nil {
			f.t.Errorf("override is not YAML: %v\n%s", err, override)
		}
		// "back" is used by the database only, and Compose checks it all the same.
		if f.drifted && strings.Count(string(override), `external: true`) < 2 {
			for _, c := range f.containers { // what Compose does to create the network anew
				if c.service == "app" {
					c.status = "exited"
				}
			}
			return "", errors.New("network shop_default has active endpoints")
		}
		var scale, have int
		fmt.Sscanf(regexp.MustCompile(`--scale app=\d+`).FindString(line), "--scale app=%d", &scale)
		for _, c := range f.containers {
			if c.service == "app" {
				have++
				c.status = "running" // Compose starts stopped copies again
			}
		}
		for ; have < scale && !f.short; have++ {
			f.event("start %s", f.add("app", image.FindStringSubmatch(string(override))[1], "starting").tag)
		}
		return "", f.fail["up"]
	case "ps":
		if f.fail["ps"] != nil {
			return "", f.fail["ps"]
		}
		var ids []string
		for _, c := range f.containers {
			if strings.Contains(line, "compose.service="+c.service+" ") && strings.Contains(line, "compose.project=shop ") {
				ids = append(ids, c.id)
			}
		}
		return strings.Join(ids, "\n"), nil
	case "inspect":
		c := f.find(args[3])
		if c == nil {
			return "", gone
		}
		switch {
		case strings.Contains(args[2], ".Mounts"):
			return c.mounts, nil
		case strings.Contains(args[2], ".Labels"):
			out, _ := json.Marshal(c.labels)
			return string(out), nil
		}
		c.checks++
		if c.health == "starting" {
			f.health(c)
		}
		return fmt.Sprintf("%s %s %d registry:5000/shop/app:%s\n", c.status, c.health, c.restarts, c.tag), nil
	case "network":
		return f.networks, nil
	case "pull":
		f.pullArgs = line
		f.event("pull %s", args[len(args)-1][strings.LastIndex(args[len(args)-1], ":")+1:])
		return "", f.fail["pull"]
	case "logs":
		return "", nil
	case "start":
		c := f.find(args[1])
		f.event("restart %s", c.tag)
		c.status = "running"
		return "", nil
	case "stop":
		c := f.find(args[1])
		if c == nil {
			return "", gone
		}
		f.event("stop %s", c.tag)
		if f.fail["stop"] == nil {
			c.status = "exited"
		}
		return "", f.fail["stop"]
	case "rm":
		c := f.find(args[2])
		if c == nil {
			return "", gone
		}
		f.event("rm %s", c.tag)
		if f.fail["rm"] != nil {
			return "", f.fail["rm"]
		}
		for i := range f.containers {
			if f.containers[i] == c {
				f.containers = append(f.containers[:i:i], f.containers[i+1:]...)
				break
			}
		}
		return "", nil
	}
	f.t.Fatalf("unexpected docker %s", line)
	return "", nil
}

// expect checks what happened, what runs and what the file says. The database must never be touched.
func (f *fakeDocker) expect(events, running, file string) {
	f.t.Helper()
	if got := strings.Join(f.events, ", "); got != events {
		f.t.Errorf("events\n got: %s\nwant: %s", got, events)
	}
	if got := f.tags("app"); got != running {
		f.t.Errorf("running: got %q, want %q", got, running)
	}
	if got := f.tags("app_db"); got != "16" {
		f.t.Errorf("the database was touched: %q", got)
	}
	if !strings.Contains(f.read(), "shop/app:"+file+"\n") {
		f.t.Errorf("the compose file does not say %s:\n%s", file, f.read())
	}
	for _, p := range []string{"dosync-swap-*", ".dosync-swap-*"} {
		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(f.file), p)); len(left) > 0 {
			f.t.Errorf("left behind: %v", left)
		}
	}
	f.events = nil
}

func must(t *testing.T, wantSwapped bool) func(bool, error) {
	return func(ok bool, err error) {
		t.Helper()
		if ok != wantSwapped || err != nil {
			t.Fatalf("swapped %v, err %v", ok, err)
		}
	}
}

// refused expects an error with why in it.
func refused(t *testing.T, why string) func(bool, error) {
	return func(ok bool, err error) {
		t.Helper()
		if ok || err == nil || !strings.Contains(err.Error(), why) {
			t.Fatalf("want an error with %q, got %v %v", why, ok, err)
		}
	}
}

func TestSwapStartsNewBeforeStoppingOld(t *testing.T) {
	f, s := newFake(t, "")
	must(t, true)(s.Update("v2"))
	f.expect("pull v2, start v2, drain 10s, write v2, stop v1, rm v1", "v2", "v2")
	if strings.Contains(f.pullArgs, "platform") {
		t.Error(f.pullArgs)
	}
	if err := s.Settle(); err != nil {
		t.Fatal(err)
	}
	must(t, false)(s.Update("v2"))
	f.expect("", "v2", "v2")
}

func TestSwapReplacesEveryCopy(t *testing.T) {
	f, s := newFake(t, "platform: linux/amd64\n    deploy: {replicas: 2}\n    labels: {dosync.swap.drain: 0s}")
	f.add("app", "v1", "healthy")
	must(t, true)(s.Update("v2"))
	f.expect("pull v2, start v2, start v2, drain 0s, write v2, stop v1, rm v1, stop v1, rm v1", "v2 v2", "v2")
	if !strings.Contains(f.pullArgs, "--platform linux/amd64") {
		t.Error(f.pullArgs)
	}
}

func TestSwapFailureLeavesOldVersionAlone(t *testing.T) {
	becomes := func(status, health string, restarts int) func(*fakeDocker) {
		return func(f *fakeDocker) {
			f.health = func(c *fakeContainer) { c.status, c.health, c.restarts = status, health, restarts }
		}
	}
	fails := func(cmd string) func(*fakeDocker) {
		return func(f *fakeDocker) { f.fail[cmd] = errors.New("broken") }
	}
	later := func(change func(*fakeContainer)) func(*fakeDocker) {
		return func(f *fakeDocker) {
			f.on["drain"] = func() { change(f.containers[len(f.containers)-1]) }
		}
	}
	const started = "pull v2, start v2, stop v2, rm v2"
	const drained = "pull v2, start v2, drain 10s, stop v2, rm v2"
	for name, c := range map[string]struct {
		set       func(*fakeDocker)
		events    string
		unhealthy bool
	}{
		"download fails":            {fails("pull"), "pull v2", false},
		"start fails":               {fails("up"), started, false},
		"nothing starts":            {func(f *fakeDocker) { f.short = true }, "pull v2", false},
		"crashes":                   {becomes("restarting", "starting", 1), "pull v2, start v2, stop v2, rm v2", true},
		"exits":                     {becomes("exited", "starting", 0), "pull v2, start v2, rm v2", true},
		"came back after a crash":   {becomes("running", "healthy", 1), started, true},
		"healthcheck fails":         {becomes("running", "unhealthy", 0), started, true},
		"no healthcheck":            {becomes("running", "none", 0), started, true},
		"never ready":               {becomes("running", "starting", 0), started, true},
		"dies during the drain":     {later(func(c *fakeContainer) { c.status = "exited" }), drained, true},
		"sick during the drain":     {later(func(c *fakeContainer) { c.health = "unhealthy" }), drained, true},
		"restarts during the drain": {later(func(c *fakeContainer) { c.restarts = 1 }), drained, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, s := newFake(t, "")
			c.set(f)
			ok, err := s.Update("v2")
			if ok || err == nil || errors.Is(err, ErrUnhealthy) != c.unhealthy {
				t.Fatal(ok, err)
			}
			if c.events != "pull v2" && !strings.Contains(err.Error(), "the old version keeps running") {
				t.Error(err)
			}
			f.expect(c.events, "v1", "v1")
		})
	}
}

func TestSwapDoesNotRetryABadVersion(t *testing.T) {
	f, s := newFake(t, "")
	healthy := f.health
	f.health = func(c *fakeContainer) { c.health = "unhealthy" }
	refused(t, "healthcheck failed")(s.Update("v2"))
	f.expect("pull v2, start v2, stop v2, rm v2", "v1", "v1")
	_, err := s.Update("v2")
	if !errors.Is(err, ErrKnownBad) {
		t.Fatal(err)
	}
	f.expect("", "v1", "v1")
	// A change to the service gives it a new chance, and so does a newer version.
	f.health = healthy
	f.write(strings.Replace(f.read(), "    \n", "    environment: {FIXED: yes}\n", 1))
	must(t, true)(s.Update("v2"))
	f.expect("pull v2, start v2, drain 10s, write v2, stop v1, rm v1", "v2", "v2")
}

func TestSwapRefusesWhatCannotRunTwice(t *testing.T) {
	for extra, why := range map[string]string{
		"container_name: shop_app":                                       "container_name",
		"network_mode: host":                                             "network_mode",
		"ports: [{target: 80, published: '80'}]":                         "port 80",
		"labels: {dosync.swap.timeout: two}":                             "not a duration",
		"labels: {dosync.swap.drain: -5s}":                               "not a duration",
		"deploy: {replicas: 0}":                                          "at least one copy",
		"deploy: {mode: global}":                                         "at least one copy",
		"mac_address: 02:42:ac:11:00:05":                                 "mac_address",
		"volumes_from: [app_db]":                                         "share the volumes of app_db",
		"networks: {default: {ipv4_address: 10.0.0.5}}":                  "fixed address",
		"volumes: [{type: volume, source: data, target: /data}]":         "two copies would write to /data",
		"volumes: [{type: bind, source: /srv, target: /srv}]":            "two copies would write to /srv",
		"labels: {traefik.http.routers.web.rule: 'Host(`new.example`)'}": "traefik labels",
	} {
		f, s := newFake(t, extra)
		refused(t, why)(s.Update("v2"))
		f.expect("", "v1", "v1")
	}
	for _, extra := range []string{
		"volumes: [{type: bind, source: /srv, target: /srv, read_only: true}, {type: tmpfs, target: /tmp}]",
		"volumes: [{type: volume, source: up, target: /up}]\n    labels: {dosync.swap.shared-volumes: 'true'}",
		"ports: [{target: 80}]",
	} {
		_, s := newFake(t, extra)
		must(t, true)(s.Update("v2"))
	}
	f, s := newFake(t, "labels: {traefik.http.middlewares.a.basicauth.users: 'bob:$apr1$x$y', dosync.swap.drain: '\"5s\"'}")
	f.containers[0].labels = map[string]string{"traefik.http.middlewares.a.basicauth.users": "bob:$apr1$x$y", "other": "x"}
	must(t, true)(s.Update("v2"))
	f.expect("pull v2, start v2, drain 5s, write v2, stop v1, rm v1", "v2", "v2")
	f, s = newFake(t, "")
	f.containers[0].mounts = `[{"Type":"volume","Name":"` + strings.Repeat("0a", 32) + `","Destination":"/data"}]`
	refused(t, "without a name")(s.Update("v2"))
	f.expect("", "v1", "v1")
	s.Service = "dosync"
	refused(t, "cannot run twice")(s.Update("v2"))
	s.Service = "app"
	f.write("services:\n  app:\n    image: registry:5000/shop/app:v1\n")
	refused(t, "name:")(s.Update("v2"))
	if _, err := s.Running(); err == nil {
		t.Error("without a name: it cannot be known what runs, so nothing may be started")
	}
	f.write("name: ${PROJECT}\nservices:\n  app:\n    image: registry:5000/shop/app:v1\n")
	refused(t, "name:")(s.Update("v2"))
}

// The file is tried out before anything is downloaded, so a version is never started only to be removed every round.
func TestSwapRefusesAFileItCannotEdit(t *testing.T) {
	for name, edit := range map[string]func(file, tag string) error{
		"image line not found": func(string, string) error { return errors.New("image line for service app not found") },
		"quote lost": func(file, tag string) error {
			return os.WriteFile(file, []byte("name: shop\nservices:\n  app:\n    image: \"registry:5000/shop/app:v2\n"), 0o644)
		},
		"other service changed": func(file, tag string) error {
			raw, _ := os.ReadFile(file)
			return os.WriteFile(file, []byte(strings.NewReplacer("app:v1", "app:v2", "postgres:16", "postgres:17").Replace(string(raw))), 0o644)
		},
		"nothing changed": func(string, string) error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			f, s := newFake(t, "")
			s.EditTag = edit
			refused(t, "cannot swap app")(s.Update("v2"))
			f.expect("", "v1", "v1")
		})
	}
	t.Run("only the real file fails", func(t *testing.T) {
		f, s := newFake(t, "")
		before := f.read()
		good := s.EditTag
		s.EditTag = func(file, tag string) error {
			if file != f.file {
				return good(file, tag)
			}
			os.WriteFile(file, nil, 0o644) // cut off half way
			return errors.New("disk full")
		}
		refused(t, "disk full")(s.Update("v2"))
		f.expect("pull v2, start v2, drain 10s, stop v2, rm v2", "v1", "v1")
		if f.read() != before {
			t.Error("the file was not put back")
		}
	})
}

func TestSwapWithEditedNetworkKeepsOldRunning(t *testing.T) {
	f, s := newFake(t, "")
	f.drifted = true
	must(t, true)(s.Update("v2"))
	f.expect("pull v2, start v2, drain 10s, write v2, stop v1, rm v1", "v2", "v2")
	// If Compose stops the old one all the same, it is started again and said.
	f, s = newFake(t, "")
	f.drifted, f.networks = true, "shop_default"
	refused(t, "the old version keeps running")(s.Update("v2"))
	f.expect("pull v2, restart v1", "v1", "v1")
}

func TestSwapLooksAgainAfterTheDownload(t *testing.T) {
	t.Run("container recreated by hand", func(t *testing.T) {
		f, s := newFake(t, "")
		f.on["pull"] = func() { f.containers = f.containers[1:]; f.add("app", "v1", "healthy") }
		must(t, true)(s.Update("v2"))
		f.expect("pull v2, start v2, drain 10s, write v2, stop v1, rm v1", "v2", "v2")
	})
	t.Run("recreated during the start", func(t *testing.T) {
		f, s := newFake(t, "")
		f.on["up"] = func() { f.add("app", "v1", "healthy"); f.fail["x"] = nil; f.containers[0].status = "exited" }
		_, err := s.Update("v2")
		if !strings.Contains(f.tags("app"), "v1") && !strings.Contains(f.tags("app"), "v2") {
			t.Fatal("nothing runs any more", err)
		}
	})
	t.Run("image changed in the file", func(t *testing.T) {
		f, s := newFake(t, "")
		f.on["pull"] = func() { f.write(strings.Replace(f.read(), "registry:5000/shop", "elsewhere/shop", 1)) }
		refused(t, "changed during the download")(s.Update("v2"))
		f.expect("pull v2", "v1", "v1")
	})
}

func TestSwapWithDeadCopies(t *testing.T) {
	t.Run("a stopped leftover does not double the service", func(t *testing.T) {
		f, s := newFake(t, "")
		f.add("app", "v1", "none").status = "exited"
		must(t, true)(s.Update("v2"))
		f.expect("pull v2, rm v1, start v2, drain 10s, write v2, stop v1, rm v1", "v2", "v2")
	})
	for _, left := range []int{0, 1} {
		t.Run(fmt.Sprintf("nothing runs, %d stopped", left), func(t *testing.T) {
			f, s := newFake(t, "")
			f.containers[0].status = "exited"
			if left == 0 {
				f.containers = f.containers[1:]
			}
			if up, err := s.Running(); up || err != nil {
				t.Fatal(up, err)
			}
			must(t, true)(s.Update("v2"))
			f.expect("pull v2, write v2, up v2", "v2", "v2")
		})
	}
	t.Run("a leftover that cannot be removed is not taken for the new version", func(t *testing.T) {
		f, s := newFake(t, "")
		f.add("app", "v2", "healthy")
		f.fail["rm"], f.fail["stop"] = errors.New("busy"), errors.New("busy")
		if err := s.Settle(); err == nil {
			t.Fatal("the round must end here")
		}
		f.events = nil
		f.short = true
		if ok, err := s.Update("v3"); ok || err == nil {
			t.Fatal(ok, err)
		}
		if !strings.Contains(f.tags("app"), "v1") || !strings.Contains(f.read(), "app:v1") {
			t.Error(f.tags("app"), f.read())
		}
	})
}

func TestSettle(t *testing.T) {
	for name, c := range map[string]struct {
		v1, v2  string // "status health", or "" for no such copy
		file    string
		events  string
		running string
		wait    bool
	}{
		"stopped before the file was written":    {"running healthy", "running healthy", "v1", "stop v2, rm v2", "v1", false},
		"stopped after the file was written":     {"running healthy", "running healthy", "v2", "stop v1, rm v1", "v2", false},
		"the right one is still starting":        {"running healthy", "running starting", "v2", "", "v1 v2", true},
		"file edited by hand to a bad version":   {"running healthy", "running unhealthy", "v2", "stop v2, rm v2", "v1", false},
		"file edited, version keeps crashing":    {"running healthy", "restarting starting", "v2", "stop v2, rm v2", "v1", false},
		"right one gone, other one serves":       {"running healthy", "exited healthy", "v2", "", "v1", false},
		"both bad":                               {"running unhealthy", "running unhealthy", "v2", "", "v1 v2", false},
		"stopped leftover":                       {"running healthy", "exited healthy", "v1", "rm v2", "v1", false},
		"old version without healthcheck counts": {"running none", "running healthy", "v1", "stop v2, rm v2", "v1", false},
		"right one stopped, other one bad":       {"exited healthy", "running unhealthy", "v1", "restart v1", "v1 v2", false},
		"right one stopped, other one crashing":  {"exited healthy", "restarting starting", "v1", "restart v1", "v1", false},
		"nothing left behind":                    {"running healthy", "", "v1", "", "v1", false},
	} {
		t.Run(name, func(t *testing.T) {
			f, s := newFake(t, "")
			f.health = func(*fakeContainer) {}
			fmt.Sscan(c.v1, &f.containers[0].status, &f.containers[0].health)
			if c.v2 != "" {
				n := f.add("app", "v2", "")
				fmt.Sscan(c.v2, &n.status, &n.health)
			}
			f.write(strings.Replace(f.read(), "app:v1", "app:"+c.file, 1))
			if err := s.Settle(); errors.Is(err, ErrStarting) != c.wait || err != nil && !c.wait {
				t.Fatal(err)
			}
			f.expect(c.events, c.running, c.file)
		})
	}
}

// A copy that crashes after a while and comes back is "starting" each time Docker is asked.
func TestSettleDoesNotWaitForACrashLoop(t *testing.T) {
	for _, v2 := range []string{"healthy", "unhealthy"} {
		f, s := newFake(t, "")
		f.health = func(c *fakeContainer) {
			if c.tag == "v3" {
				c.health = "healthy"
			}
		}
		f.containers[0].health, f.containers[0].restarts = "starting", 7
		f.add("app", "v2", v2)
		for round := 0; round < 3; round++ {
			if s.Settle() == nil {
				s.Update("v3")
			}
		}
		if f.tags("app") != "v3" {
			t.Errorf("v2 %s: v3 was not deployed, runs %q", v2, f.tags("app"))
		}
	}
}

// Whatever moment DOSync is killed at, the next rounds end with one good version, and something runs all the time.
func TestSwapKilledAnywhere(t *testing.T) {
	type killed struct{}
	for _, goodVersion := range []bool{true, false} {
		for step := 1; ; step++ {
			f, s := newFake(t, "")
			if !goodVersion {
				f.health = func(c *fakeContainer) {
					if c.checks > 2 {
						c.health = "unhealthy"
					}
				}
			}
			n, kill := 0, true
			real := f.run
			runDocker = func(args ...string) (string, error) {
				if f.tags("app") == "" {
					t.Fatalf("step %d: nothing runs", step)
				}
				if n++; n == step && kill {
					panic(killed{})
				}
				return real(args...)
			}
			finished := func() (done bool) {
				defer func() {
					if r := recover(); r != nil {
						if _, ok := r.(killed); !ok {
							panic(r)
						}
					}
				}()
				s.Update("v2")
				return true
			}()
			kill = false
			for round := 0; round < 4; round++ {
				if up, err := s.Running(); !up || err != nil {
					t.Fatalf("step %d: up %v %v", step, up, err)
				}
				if s.Settle() == nil {
					s.Update("v2")
				}
			}
			want := "v2"
			if !goodVersion {
				want = "v1"
			}
			if f.tags("app") != want || !strings.Contains(f.read(), "app:"+want) || f.tags("app_db") != "16" {
				t.Errorf("killed at step %d: runs %q, want %q\n%s", step, f.tags("app"), want, f.read())
			}
			if finished {
				if step < 20 {
					t.Errorf("only %d steps were tried", step)
				}
				break
			}
		}
	}
}

// The same for every Docker command that fails once.
func TestSwapAnyCommandFailsOnce(t *testing.T) {
	for step := 1; step < 200; step++ {
		f, s := newFake(t, "")
		n := 0
		real := f.run
		runDocker = func(args ...string) (string, error) {
			if f.tags("app") == "" {
				t.Fatalf("step %d: nothing runs", step)
			}
			if n++; n == step {
				return "", errors.New("daemon busy")
			}
			return real(args...)
		}
		for round := 0; round < 5; round++ {
			if s.Settle() == nil {
				s.Update("v2")
			}
		}
		if f.tags("app") != "v2" || !strings.Contains(f.read(), "app:v2") {
			t.Errorf("command %d failed once: runs %q\n%s", step, f.tags("app"), f.read())
		}
	}
}

// The only copy that runs is a leftover that never proved itself: it must not become the recorded version.
func TestUnprovenLeftoverIsNotRecorded(t *testing.T) {
	f, s := newFake(t, "")
	f.health = func(*fakeContainer) {}
	f.containers[0].status = "exited"
	f.add("app", "v2", "starting")
	if _, err := s.Update("v2"); !errors.Is(err, ErrStarting) {
		t.Fatal(err)
	}
	f.expect("", "v2", "v1")
	f.containers[2].health = "unhealthy"
	for round := 0; round < 3; round++ {
		if s.Settle() == nil {
			s.Update("v2")
		}
	}
	if f.tags("app") != "v1" || !strings.Contains(f.read(), "app:v1") {
		t.Errorf("runs %q\n%s", f.tags("app"), f.read())
	}
}

func TestSwapDependencyIsFound(t *testing.T) {
	f, _ := newFake(t, "")
	if found, healthy, _ := swapDependency("app", "shop"); !found || !healthy {
		t.Error("the copy was not found", found, healthy)
	}
	f.containers[0].health = "unhealthy"
	if found, healthy, _ := swapDependency("app", "shop"); !found || healthy {
		t.Error(found, healthy)
	}
	if found, _, _ := swapDependency("other", "shop"); found {
		t.Error("found something that is not there")
	}
}

func TestSplitImage(t *testing.T) {
	for in, want := range map[string]string{
		"registry:5000/a/b:v1": "registry:5000/a/b v1 true", "registry:5000/a/b": "registry:5000/a/b latest false",
		"a/b:v1@sha256:00": "a/b v1 false", "nginx": "nginx latest false",
	} {
		if r, tag, ok := splitImage(in); fmt.Sprint(r, " ", tag, " ", ok) != want {
			t.Errorf("%s: %s %s %v", in, r, tag, ok)
		}
	}
}
