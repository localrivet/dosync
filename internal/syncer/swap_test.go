package syncer

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOnlyTheLabelTurnsSwapOn(t *testing.T) {
	for _, l := range []ServiceLabels{nil, {}, {"dosync.swap": "false"}, {"dosync.swap.drain": "5s"}, {"dosync.skip": "true"}} {
		if l.ShouldSwap() {
			t.Errorf("%v must use the ordinary update", l)
		}
	}
	for _, v := range []string{"true", `"true"`} { // the second is how dosync.skip is written in a list
		if !(ServiceLabels{"dosync.swap": v}).ShouldSwap() {
			t.Errorf("dosync.swap=%s must swap", v)
		}
	}
}

// Without the label a service is judged by container names alone, as always. With it, names do not count.
func TestIsRunning(t *testing.T) {
	names := []string{"shop_app", "other_web"}
	file := filepath.Join(t.TempDir(), "compose.yaml")
	if !isRunning("app", Service{}, names, "/does/not/exist", false) || isRunning("db", Service{}, names, "/does/not/exist", false) {
		t.Error("a service without the label is judged differently than before")
	}
	// No name: in the file, so it cannot be known: leave the service alone rather than start a second one.
	os.WriteFile(file, []byte("services:\n  web:\n    image: a:v1\n"), 0o644)
	if !isRunning("web", Service{Labels: ServiceLabels{"dosync.swap": "true"}}, nil, file, false) {
		t.Error("a service that cannot be judged must be left alone")
	}
}
