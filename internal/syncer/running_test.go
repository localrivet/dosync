package syncer

import (
	"os"
	"path/filepath"
	"testing"

	"dosync/internal/config"

	"gopkg.in/yaml.v3"
)

const named = "name: shop\nservices:\n  db:\n    image: postgres:16\n"
const unnamed = "services:\n  db:\n    image: postgres:16\n"

func TestRunningServiceIsRecognisedByLabel(t *testing.T) {
	t.Setenv("COMPOSE_PROJECT_NAME", "")
	tests := []struct {
		title    string
		file     string
		resolved string // what docker compose config answers inside DOSync's container
		own      string
		ps       string
		want     bool
	}{
		{"Compose's own name", named, named, "", "shop-db-1|shop|db|False", true},
		{"a name of its own", named, named, "", "postgres-main|shop|db|False", true},
		{"old name check without labels", named, named, "", "almatuck_db", true},
		{"exact name without labels", named, named, "", "db|||", true},
		{"nothing runs", named, named, "", "", false},
		{"another service", named, named, "", "shop-web-1|shop|web|False", false},
		{"same service of another project", named, named, "", "blog-db-1|blog|db|False", false},
		{"docker compose run is not the service", named, named, "", "shop-db-run-1a2b|shop|db|True", false},
		{"no name, project known from DOSync's container", unnamed, "name: app\n" + unnamed, "shop", "shop-db-1|shop|db|False", true},
		{"no name, other project", unnamed, "name: app\n" + unnamed, "shop", "blog-db-1|blog|db|False", false},
		{"no name, earlier copy in project app", unnamed, "name: app\n" + unnamed, "shop", "app-db-1|app|db|False", true},
		{"no name, project unknown", unnamed, "name: app\n" + unnamed, "", "shop-db-1|shop|db|False", true},
	}
	defer func(f func() string) { ownProject = f }(ownProject)
	for _, tt := range tests {
		t.Run(tt.title, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "compose.yaml")
			if err := os.WriteFile(file, []byte(tt.file), 0o644); err != nil {
				t.Fatal(err)
			}
			ownProject = func() string { return tt.own }
			projects, any := composeProjects([]byte(tt.resolved), file)
			if got := hasRunningContainer("db", parseRunningContainers(tt.ps), projects, any); got != tt.want {
				t.Errorf("running = %v, want %v (projects %v, any %v)", got, tt.want, projects, any)
			}
		})
	}
}

// Versions 3.4 and later of the semver package choose other tags. Existing installations would get another image
// without asking for it.
func TestTagChoiceStaysAsReleased(t *testing.T) {
	tests := []struct {
		rng  string
		tags []string
		want string
	}{
		{"*", []string{"01.2.3", "1.2.2"}, "1.2.2"},
		{">=1.0.0-0 <2.0.0", []string{"1.5.0-alpine", "1.2.3", "2.0.0-0"}, "1.2.3"},
		{"!=1.2.3", []string{"2.1.0-rc1"}, "2.1.0-rc1"},
	}
	for _, tt := range tests {
		got := selectSemver(t, tt.tags, tt.rng)
		if got != tt.want {
			t.Errorf("range %q of %v: got %q, want %q", tt.rng, tt.tags, got, tt.want)
		}
	}
}

func selectSemver(t *testing.T, tags []string, rng string) string {
	t.Helper()
	var policy config.ImagePolicy
	if err := yaml.Unmarshal([]byte("policy:\n  semver:\n    range: '"+rng+"'\n"), &policy); err != nil {
		t.Fatal(err)
	}
	got, err := SelectTagByImagePolicy(tags, &policy)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
