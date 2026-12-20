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

// Without the swap label the container names DOSync always knew still count. With it, names do not.
func TestIsRunning(t *testing.T) {
	names := []runningContainer{{name: "shop_app"}, {name: "other_web"}}
	file := filepath.Join(t.TempDir(), "compose.yaml")
	if !isRunning("app", Service{}, names, nil, false, "/does/not/exist", false) || isRunning("db", Service{}, names, nil, false, "/does/not/exist", false) {
		t.Error("a service without the label is judged differently than before")
	}
	// No name: in the file, so it cannot be known: leave the service alone rather than start a second one.
	os.WriteFile(file, []byte("services:\n  web:\n    image: a:v1\n"), 0o644)
	if !isRunning("web", Service{Labels: ServiceLabels{"dosync.swap": "true"}}, nil, nil, false, file, false) {
		t.Error("a service that cannot be judged must be left alone")
	}
}
