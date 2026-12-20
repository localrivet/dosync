//go:build docker

// Package swap tries dosync.swap with real containers: the DOSync image built from this repository, a registry, an
// app behind Caddy, and Postgres. It needs Docker, the ports 5055 and 18055, and a few minutes:
//
//	go test -tags docker -v -timeout 20m ./test/swap
//
// SWAP_TEST_BASE=localrivet/dosync:v0.3.28 puts the new program into that image instead of building the Dockerfile, to
// try it with the Docker and Compose versions of a release.
package swap

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	project = "dosyncswaptest"
	// DOSync lists the tags of "registry:port/path" at "path", without the registry. So the path names a registry too:
	// 127.0.0.1 port 80, which is the test registry, because DOSync runs in its network. Images go to both names.
	repo    = "localhost:5055/127.0.0.1/swaptest"
	listing = "localhost:5055/swaptest"
	site    = "http://127.0.0.1:18055"
)

// The app opens its port when it is ready, finishes running requests on SIGTERM, and can be built broken.
const appSource = `package main

import ("context";"fmt";"net/http";"os";"os/signal";"syscall";"time")

var version, broken string

func main() {
	if len(os.Args) > 1 {
		r, err := http.Get("http://127.0.0.1:8080/")
		if err != nil || r.StatusCode != 200 { os.Exit(1) }
		return
	}
	if broken != "" { fmt.Println("cannot start: broken on purpose"); select {} }
	time.Sleep(12 * time.Second) // longer than the proxy waits, so a gap shows up as lost requests
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, version) })
	http.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) { time.Sleep(22 * time.Second); fmt.Fprint(w, "done by "+version) })
	srv := &http.Server{Addr: ":8080"}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	go srv.ListenAndServe()
	<-ctx.Done()
	c, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	srv.Shutdown(c)
}
`

const composeFile = `name: dosyncswaptest
services:
  db:
    image: postgres:16-alpine
    container_name: dosyncswaptest_db
    environment: [POSTGRES_PASSWORD=test-only]
    volumes: [data:/var/lib/postgresql/data]
    networks: [default, back]
    healthcheck: {test: [CMD, pg_isready, -U, postgres], interval: 2s, timeout: 2s, retries: 20}
    labels: [dosync.skip=true]
  app:
    image: localhost:5055/127.0.0.1/swaptest:main-1
    depends_on: {db: {condition: service_healthy}}
    stop_grace_period: 30s
    healthcheck: {test: [CMD, /app, check], interval: 1s, timeout: 2s, retries: 8, start_period: 20s}
    labels:
      dosync.swap: "true"
      dosync.swap.drain: 4s
      test.dollar: "a$$b"
  web:
    image: caddy:2-alpine
    container_name: dosyncswaptest_web
    ports: ["127.0.0.1:18055:80"]
    volumes: [./Caddyfile:/etc/caddy/Caddyfile:ro]
    labels: [dosync.skip=true]
  plain:
    image: traefik/whoami:v1.10.0
    container_name: dosyncswaptest_plain
networks:
  default: {}
  back: {}
volumes:
  data: {}
`

const caddyfile = `{
	admin off
}
:80 {
	reverse_proxy {
		dynamic a app 8080 {
			refresh 1s
		}
		lb_try_duration 10s
		lb_try_interval 100ms
		transport http {
			dial_timeout 1s
		}
	}
}
`

const dosyncYaml = `registry:
  custom:
    image_policy:
      filterTags: {pattern: '^main-(?P<n>\d+)$', extract: n}
      policy: {numerical: {order: desc}}
  dockerhub:
    image_policy:
      filterTags: {pattern: '^v1\.11\.\d+$'}
      policy: {alphabetical: {order: desc}}
`

type bench struct {
	*testing.T
	dir, arch string
}

func (b bench) docker(args ...string) string {
	b.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		b.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func (b bench) compose(args ...string) string {
	b.Helper()
	return b.docker(append([]string{"compose", "-f", filepath.Join(b.dir, "compose.yaml")}, args...)...)
}

func (b bench) put(name, content string) {
	b.Helper()
	if err := os.WriteFile(filepath.Join(b.dir, name), []byte(content), 0o644); err != nil {
		b.Fatal(err)
	}
}

func (b bench) file() string {
	raw, err := os.ReadFile(filepath.Join(b.dir, "compose.yaml"))
	if err != nil {
		b.Fatal(err)
	}
	return string(raw)
}

// release builds a version and pushes it to the test registry.
func (b bench) release(version string, broken bool) {
	b.Helper()
	dir := b.TempDir()
	os.WriteFile(filepath.Join(dir, "main.go"), []byte(appSource), 0o644)
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module app\n\ngo 1.21\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n"), 0o644)
	flags := "-s -w -X main.version=" + version
	if broken {
		flags += " -X main.broken=yes"
	}
	build := exec.Command("go", "build", "-ldflags", flags, "-o", "app", ".")
	build.Dir, build.Env = dir, append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+b.arch)
	if out, err := build.CombinedOutput(); err != nil {
		b.Fatalf("%v\n%s", err, out)
	}
	for _, name := range []string{repo, listing} { // the listing last: DOSync acts as soon as it is there
		b.docker("build", "-q", "-t", name+":"+version, dir)
		b.docker("push", "-q", name+":"+version)
	}
}

func (b bench) copies(service string) []string {
	b.Helper()
	return strings.Fields(b.docker("ps", "-a", "-q", "--no-trunc", "--filter", "label=com.docker.compose.project="+project,
		"--filter", "label=com.docker.compose.service="+service))
}

func (b bench) started(container string) string {
	b.Helper()
	return b.docker("inspect", "-f", "{{.Id}} {{.State.StartedAt}} {{.RestartCount}}", container)
}

func (b bench) until(what string, limit time.Duration, ok func() bool) {
	b.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if ok() {
			return
		}
	}
	b.Fatalf("not within %s: %s\nDOSync says:\n%s", limit, what, b.docker("logs", "--tail", "60", project+"_dosync"))
}

func get(url string) (string, error) {
	c := http.Client{Timeout: 40 * time.Second}
	r, err := c.Get(url)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	body, err := io.ReadAll(r.Body)
	if err == nil && r.StatusCode != 200 {
		err = fmt.Errorf("status %d", r.StatusCode)
	}
	return string(body), err
}

// settled: one copy of the service, it is the wanted version, and the file says so.
func (b bench) settled(version string) func() bool {
	return func() bool {
		ids := b.copies("app")
		if len(ids) != 1 || !strings.Contains(b.file(), repo+":"+version+"\n") {
			return false
		}
		out, err := exec.Command("docker", "inspect", "-f", "{{.Config.Image}} {{.State.Health.Status}}", ids[0]).Output()
		return err == nil && strings.TrimSpace(string(out)) == repo+":"+version+" healthy"
	}
}

func (b bench) startDosync() {
	b.Helper()
	b.docker("run", "-d", "--name", project+"_dosync", "--network", "container:"+project+"_registry",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-v", filepath.Join(b.dir, "compose.yaml")+":/app/compose.yaml",
		"-v", filepath.Join(b.dir, "dosync.yaml")+":/app/dosync.yaml:ro",
		"-v", filepath.Join(b.dir, "docker")+":/usr/local/bin/docker:ro", "-e", "CHECK_INTERVAL=3s", "-e", "VERBOSE=true", "-e", "SYNC_ROLLING_UPDATE=false",
		project+"-dosync")
}

// load sends requests all the time and counts those that do not get an answer.
type load struct {
	sync.Mutex
	good    int
	slowest time.Duration
	failed  []string
	seen    map[string]int
}

func (l *load) run(ctx context.Context) {
	for ctx.Err() == nil {
		start := time.Now()
		body, err := get(site)
		l.Lock()
		if took := time.Since(start); took > l.slowest {
			l.slowest = took
		}
		if err != nil {
			l.failed = append(l.failed, time.Now().Format("15:04:05.000 ")+err.Error())
		} else {
			l.good++
			l.seen[body]++
		}
		l.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
}

// report fails the test if a request was lost since the last report.
func (l *load) report(b bench) {
	b.Helper()
	b.until("the step has seen visitors", 30*time.Second, func() bool {
		l.Lock()
		defer l.Unlock()
		return l.good >= 100
	})
	l.Lock()
	defer l.Unlock()
	b.Logf("%d requests answered %v, %d lost, the slowest took %s", l.good, l.seen, len(l.failed), l.slowest.Round(time.Millisecond))
	if l.slowest > 5*time.Second {
		b.Errorf("a visitor waited %s", l.slowest)
	}
	if len(l.failed) > 0 {
		b.Errorf("lost requests: %s", strings.Join(l.failed, "\n"))
	}
	l.good, l.slowest, l.failed, l.seen = 0, 0, nil, map[string]int{}
}

func TestSwapWithRealContainers(t *testing.T) {
	b := bench{T: t, dir: t.TempDir()}
	b.arch = b.docker("version", "-f", "{{.Server.Arch}}")
	cleanup := func() {
		exec.Command("docker", "rm", "-f", "-v", project+"_dosync").Run()
		exec.Command("docker", "compose", "-f", filepath.Join(b.dir, "compose.yaml"), "down", "-v", "-t", "1").Run()
		exec.Command("docker", "rm", "-f", "-v", project+"_registry").Run()
		for i := 1; i <= 5; i++ {
			exec.Command("docker", "rmi", fmt.Sprintf("%s:main-%d", repo, i), fmt.Sprintf("%s:main-%d", listing, i)).Run()
		}
		exec.Command("docker", "rmi", project+"-dosync").Run()
	}
	b.put("compose.yaml", composeFile)
	b.put("Caddyfile", caddyfile)
	b.put("dosync.yaml", dosyncYaml)
	// DOSync deletes all unused images after an update. On this machine it must not.
	b.put("docker", "#!/bin/sh\n[ \"$1 $2\" = \"image prune\" ] && exit 0\nexec /usr/bin/docker \"$@\"\n")
	if err := os.Chmod(filepath.Join(b.dir, "docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	cleanup()
	t.Cleanup(cleanup)

	if base := os.Getenv("SWAP_TEST_BASE"); base == "" {
		b.docker("build", "-q", "-t", project+"-dosync", "../..")
	} else {
		dir := t.TempDir()
		build := exec.Command("go", "build", "-o", filepath.Join(dir, "dosync"), "../..")
		build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+b.arch)
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM "+base+"\nCOPY dosync /app/dosync\n"), 0o644)
		b.docker("build", "-q", "-t", project+"-dosync", dir)
	}
	t.Log(b.docker("run", "--rm", "--entrypoint", "docker", project+"-dosync", "compose", "version"))
	b.docker("run", "-d", "--name", project+"_registry", "-p", "127.0.0.1:5055:80", "-e", "REGISTRY_HTTP_ADDR=:80", "registry:2")
	b.until("registry answers", 30*time.Second, func() bool { _, err := get("http://127.0.0.1:5055/v2/"); return err == nil })
	b.release("main-1", false)
	b.compose("up", "-d", "--wait")
	db, web := b.started(project+"_db"), b.started(project+"_web")
	b.docker("exec", project+"_db", "psql", "-U", "postgres", "-c", "create table kept (n int); insert into kept values (42)")
	others := func() {
		t.Helper()
		if b.started(project+"_db") != db || b.started(project+"_web") != web {
			t.Error("the database or the proxy was restarted")
		}
		if out := b.docker("exec", project+"_db", "psql", "-U", "postgres", "-tAc", "select n from kept"); out != "42" {
			t.Error("data in the database:", out)
		}
		for _, n := range []string{"default", "back"} {
			if !strings.Contains(b.docker("network", "inspect", project+"_"+n), project+"_db") {
				t.Error("the database was cut off from network", n)
			}
		}
	}
	b.startDosync()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	l := &load{seen: map[string]int{}}
	for i := 0; i < 4; i++ {
		go l.run(ctx)
	}

	// 1. A good version, while a request is running that takes longer than the whole swap.
	b.release("main-2", false)
	b.until("two versions side by side", 2*time.Minute, func() bool { return len(b.copies("app")) == 2 })
	slow := make(chan string, 1)
	go func() { out, err := get(site + "/slow"); slow <- fmt.Sprint(out, err) }()
	b.until("main-2 runs alone", 2*time.Minute, b.settled("main-2"))
	if got := <-slow; !strings.HasPrefix(got, "done by main-") || !strings.HasSuffix(got, "<nil>") {
		t.Error("the slow request was cut off:", got)
	} else {
		t.Log("slow request:", got)
	}
	l.report(b)
	others()

	// 2. "docker compose up -d" afterwards, with the Compose version that did the swap: nothing may be recreated. (Another
	// version can recreate any container, swapped or not.)
	before := b.copies("app")
	b.docker("exec", project+"_dosync", "docker", "compose", "-f", "/app/compose.yaml", "up", "-d", "--no-deps", "app")
	if after := b.copies("app"); strings.Join(after, " ") != strings.Join(before, " ") {
		t.Error("docker compose up -d recreated the app after a swap")
	}
	l.report(b)

	// 3. A broken version: the old one stays, and the broken one is not tried again and again.
	b.release("main-3", true)
	b.until("DOSync gives up on main-3", 2*time.Minute, func() bool {
		return strings.Contains(b.docker("logs", project+"_dosync"), "this version was not healthy before")
	})
	if !b.settled("main-2")() {
		t.Error("main-2 should still run alone:", b.docker("ps", "-a"))
	}
	if n := strings.Count(b.docker("logs", project+"_dosync"), "starting main-3 beside"); n != 1 {
		t.Errorf("main-3 was started %d times", n)
	}
	l.Lock()
	_, has := l.seen["main-3"]
	l.Unlock()
	if has {
		t.Error("main-3 answered a visitor")
	}
	l.report(b)
	others()

	// 4. Networks were edited, also the one only the database uses. Compose on its own would stop the old version.
	b.put("compose.yaml", strings.NewReplacer("default: {}", "default: {labels: {edited: yes-1}}", "back: {}", "back: {labels: {edited: yes-2}}").Replace(b.file()))
	b.release("main-4", false)
	b.until("two versions side by side", 2*time.Minute, func() bool { return len(b.copies("app")) == 2 })
	b.until("main-4 runs alone", 2*time.Minute, b.settled("main-4"))
	l.report(b)
	others()

	// 5. DOSync is killed in the middle and comes back.
	b.release("main-5", false)
	b.until("two versions side by side", 2*time.Minute, func() bool { return len(b.copies("app")) == 2 })
	b.docker("kill", project+"_dosync")
	b.docker("rm", project+"_dosync")
	time.Sleep(5 * time.Second)
	l.report(b)
	b.startDosync()
	b.until("main-5 runs alone", 2*time.Minute, b.settled("main-5"))
	l.report(b)
	others()

	// 6. The service without the label was updated the ordinary way, meanwhile.
	b.until("plain was updated", 2*time.Minute, func() bool {
		out, err := exec.Command("docker", "inspect", "-f", "{{.Config.Image}} {{.State.Status}}", project+"_plain").Output()
		return err == nil && regexp.MustCompile(`^traefik/whoami:v1\.11\.\d+ running\s*$`).Match(out)
	})
	if !regexp.MustCompile(`image: traefik/whoami:v1\.11\.\d+\n`).MatchString(b.file()) {
		t.Error("the file does not name the new version of plain:\n" + b.file())
	}
	others()

	logs := b.docker("logs", project+"_dosync")
	var swaps bytes.Buffer
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "SWAP") {
			swaps.WriteString(line + "\n")
		}
	}
	t.Logf("DOSync since its restart:\n%s", swaps.String())
	if m := regexp.MustCompile(`(?i)panic|goroutine`).FindString(logs); m != "" {
		t.Error("DOSync crashed:", logs)
	}
}
