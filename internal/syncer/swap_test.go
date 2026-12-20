package syncer

import "testing"

func TestOnlyTheLabelTurnsSwapOn(t *testing.T) {
	for _, l := range []ServiceLabels{nil, {}, {"dosync.swap": "false"}, {"dosync.swap.drain": "5s"}, {"dosync.skip": "true"}} {
		if l.ShouldSwap() {
			t.Errorf("%v must use the ordinary update", l)
		}
	}
	if !(ServiceLabels{"dosync.swap": "true"}).ShouldSwap() {
		t.Error("dosync.swap=true must swap")
	}
	// Without the label Docker is not even asked: the file does not exist.
	if swapRunning("app", Service{}, "/does/not/exist", false) {
		t.Error("a service without the label is judged as before")
	}
}
