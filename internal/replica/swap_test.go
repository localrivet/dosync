package replica

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// fakeDocker behaves like the Docker CLI for one compose project, and writes down what happened in order.
type fakeDocker struct {
	t          *testing.T
	file       string
	config     string // the answer to "compose config --format json"
	containers []*fakeContainer
	next       int
	events     []string
	fail       map[string]error // by subcommand: pull, up, stop, ps
	health     func(tag string, checks int) string
	short      bool // "up" starts nothing
}

type fakeContainer struct {
	id, service, tag, status string
	checks                   int
}

const swapCompose = `name: shop
services:
  app:
    image: registry:5000/shop/app:v1
    labels:
      dosync.swap: "true"
  app_db:
    image: postgres:16
`

func newFake(t *testing.T, extra string) (*fakeDocker, Swap) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	f := &fakeDocker{t: t, file: filepath.Join(dir, "compose.yaml"), next: 1, fail: map[string]error{}}
	f.health = func(_ string, checks int) string {
		if checks < 3 {
			return "running starting 0"
		}
		return "running healthy 0"
	}
	if err := os.WriteFile(f.file, []byte(swapCompose), 0o644); err != nil {
		t.Fatal(err)
	}
	f.config = `{"services":{"app":{"image":"registry:5000/shop/app:v1"` + extra + `},"app_db":{"image":"postgres:16"}}}`
	f.add("app", "v1")
	f.add("app_db", "16")
	oldRun, oldSleep := runDocker, swapSleep
	runDocker = f.run
	swapSleep = func(d time.Duration) {
		if d != time.Second {
			f.event("drain %s", d)
		}
	}
	t.Cleanup(func() { runDocker, swapSleep = oldRun, oldSleep })
	s := Swap{Service: "app", FilePath: f.file}
	s.WriteTag = func(tag string) error {
		f.event("write %s", tag)
		f.config = regexp.MustCompile(`shop/app:\w+`).ReplaceAllString(f.config, "shop/app:"+tag)
		return nil
	}
	return f, s
}

func (f *fakeDocker) event(format string, a ...any) {
	f.events = append(f.events, fmt.Sprintf(format, a...))
}

func (f *fakeDocker) add(service, tag string) *fakeContainer {
	c := &fakeContainer{id: fmt.Sprintf("c%d", f.next), service: service, tag: tag, status: "running"}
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
	f.t.Fatalf("no container %s", id)
	return nil
}

func (f *fakeDocker) run(args ...string) (string, error) {
	f.t.Helper()
	line := strings.Join(args, " ")
	switch {
	case args[0] == "compose" && strings.Contains(line, " config "):
		return f.config, nil
	case args[0] == "compose":
		for _, want := range []string{"--no-deps", "--no-recreate", "--project-name shop", "-f " + f.file} {
			if !strings.Contains(line, want) {
				f.t.Errorf("up without %q: %s", want, line)
			}
		}
		if args[len(args)-1] != "app" {
			f.t.Errorf("up touches something else than the service: %s", line)
		}
		override, err := os.ReadFile(args[4])
		if err != nil {
			f.t.Fatal(err)
		}
		m := regexp.MustCompile(`image: "registry:5000/shop/app:(\w+)"`).FindSubmatch(override)
		if m == nil {
			f.t.Fatalf("override: %s", override)
		}
		var scale, have int
		fmt.Sscanf(regexp.MustCompile(`--scale app=\d+`).FindString(line), "--scale app=%d", &scale)
		for _, c := range f.containers {
			if c.service == "app" {
				have++
			}
		}
		for ; have < scale && !f.short; have++ {
			c := f.add("app", string(m[1]))
			f.event("start %s", c.tag)
		}
		return "", f.fail["up"]
	case args[0] == "ps":
		var ids []string
		for _, c := range f.containers {
			if strings.Contains(line, "compose.service="+c.service+" ") && strings.Contains(line, "compose.project=shop ") {
				ids = append(ids, c.id)
			}
		}
		return strings.Join(ids, "\n"), f.fail["ps"]
	case args[0] == "inspect":
		c := f.find(args[3])
		if strings.Contains(args[2], ".Config.Image") {
			return fmt.Sprintf("%v registry:5000/shop/app:%s\n", c.status == "running", c.tag), nil
		}
		c.checks++
		return f.health(c.tag, c.checks), nil
	case args[0] == "pull":
		f.event("pull %s", args[2])
		return "", f.fail["pull"]
	case args[0] == "stop":
		c := f.find(args[1])
		f.event("stop %s", c.tag)
		if f.fail["stop"] == nil {
			c.status = "exited"
		}
		return "", f.fail["stop"]
	case args[0] == "rm":
		c := f.find(args[2])
		f.event("rm %s", c.tag)
		for i := range f.containers {
			if f.containers[i] == c {
				f.containers = append(f.containers[:i], f.containers[i+1:]...)
				break
			}
		}
		return "", nil
	}
	f.t.Fatalf("unexpected docker %s", line)
	return "", nil
}

func (f *fakeDocker) expect(events, running string) {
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
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(f.file), "dosync-swap-*")); len(left) > 0 {
		f.t.Errorf("left behind: %v", left)
	}
}

func TestSwapStartsNewBeforeStoppingOld(t *testing.T) {
	f, s := newFake(t, "")
	if ok, err := s.Update("v2"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.expect("pull registry:5000/shop/app:v2, start v2, write v2, drain 10s, stop v1, rm v1", "v2")
	// The next round has nothing to do.
	f.events = nil
	if ok, err := s.Update("v2"); ok || err != nil {
		t.Fatal(ok, err)
	}
	f.expect("", "v2")
}

func TestSwapReplacesEveryCopy(t *testing.T) {
	f, s := newFake(t, `,"labels":{"dosync.swap.drain":"0s"}`)
	f.add("app", "v1")
	if ok, err := s.Update("v2"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.expect("pull registry:5000/shop/app:v2, start v2, start v2, write v2, drain 0s, stop v1, rm v1, stop v1, rm v1", "v2 v2")
}

func TestSwapFailureLeavesOldVersionAlone(t *testing.T) {
	const pulled = "pull registry:5000/shop/app:v2"
	cases := map[string]struct {
		set       func(*fakeDocker)
		events    string
		unhealthy bool
	}{
		"download fails": {func(f *fakeDocker) { f.fail["pull"] = errors.New("no network") }, pulled, false},
		"start fails":    {func(f *fakeDocker) { f.fail["up"] = errors.New("bad command") }, pulled + ", start v2, stop v2, rm v2", false},
		"nothing starts": {func(f *fakeDocker) { f.short = true }, pulled, false},
		"crashes": {func(f *fakeDocker) {
			f.health = func(string, int) string { return "restarting starting 1" }
		}, pulled + ", start v2, stop v2, rm v2", true},
		"came back after a crash": {func(f *fakeDocker) {
			f.health = func(string, int) string { return "running healthy 1" }
		}, pulled + ", start v2, stop v2, rm v2", true},
		"healthcheck fails": {func(f *fakeDocker) {
			f.health = func(string, int) string { return "running unhealthy 0" }
		}, pulled + ", start v2, stop v2, rm v2", true},
		"no healthcheck": {func(f *fakeDocker) {
			f.health = func(string, int) string { return "running none 0" }
		}, pulled + ", start v2, stop v2, rm v2", true},
		"never ready": {func(f *fakeDocker) {
			f.health = func(string, int) string { return "running starting 0" }
		}, pulled + ", start v2, stop v2, rm v2", true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, s := newFake(t, "")
			c.set(f)
			ok, err := s.Update("v2")
			if ok || err == nil || errors.Is(err, ErrUnhealthy) != c.unhealthy {
				t.Fatal(ok, err)
			}
			f.expect(c.events, "v1")
		})
	}
	t.Run("compose file cannot be written", func(t *testing.T) {
		f, s := newFake(t, "")
		s.WriteTag = func(string) error { return errors.New("disk full") }
		if ok, err := s.Update("v2"); ok || err == nil {
			t.Fatal(ok, err)
		}
		f.expect(pulled+", start v2, stop v2, rm v2", "v1")
	})
}

func TestSwapRefusesWhatCannotRunTwice(t *testing.T) {
	for extra, why := range map[string]string{
		`,"container_name":"shop_app"`:              "container_name",
		`,"network_mode":"host"`:                    "network_mode",
		`,"ports":[{"target":80,"published":"80"}]`: "port 80",
		`,"labels":{"dosync.swap.timeout":"two"}`:   "not a duration",
		`,"labels":{"dosync.swap.drain":"-5s"}`:     "not a duration",
	} {
		f, s := newFake(t, extra)
		if ok, err := s.Update("v2"); ok || err == nil || !strings.Contains(err.Error(), why) {
			t.Error(extra, ok, err)
		}
		f.expect("", "v1")
	}
	f, s := newFake(t, "")
	os.WriteFile(f.file, []byte("services:\n  app:\n    image: a:v1\n"), 0o644)
	if _, err := s.Update("v2"); err == nil || !strings.Contains(err.Error(), "name:") {
		t.Error(err)
	}
	s.Service = "dosync"
	if _, err := s.Update("v2"); err == nil {
		t.Error("DOSync must not swap itself")
	}
	f.expect("", "v1")
}

func TestSwapFinishesWhatWasInterrupted(t *testing.T) {
	t.Run("before the new version was healthy", func(t *testing.T) {
		f, s := newFake(t, "")
		f.add("app", "v2")
		if ok, err := s.Update("v2"); !ok || err != nil {
			t.Fatal(ok, err)
		}
		f.expect("stop v2, rm v2, pull registry:5000/shop/app:v2, start v2, write v2, drain 10s, stop v1, rm v1", "v2")
	})
	t.Run("after the compose file was written", func(t *testing.T) {
		f, s := newFake(t, "")
		f.add("app", "v2")
		s.WriteTag("v2")
		f.events = nil
		if ok, err := s.Update("v2"); ok || err != nil {
			t.Fatal(ok, err)
		}
		f.expect("stop v1, rm v1", "v2")
	})
	t.Run("the right version is not running", func(t *testing.T) {
		f, s := newFake(t, "")
		f.add("app", "v2")
		f.containers[0].status = "exited" // v1, what the file says
		if _, err := s.Update("v2"); err != nil {
			t.Fatal(err)
		}
		if f.tags("app") == "" {
			t.Error("the only running copy was removed")
		}
	})
}

func TestSplitImage(t *testing.T) {
	for in, want := range map[string][2]string{
		"registry:5000/a/b:v1": {"registry:5000/a/b", "v1"}, "registry:5000/a/b": {"registry:5000/a/b", "latest"},
		"a/b:v1@sha256:00": {"a/b", "v1"}, "nginx": {"nginx", "latest"},
	} {
		if r, tag := splitImage(in); r != want[0] || tag != want[1] {
			t.Errorf("%s: %s %s", in, r, tag)
		}
	}
}
