package media

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestConcurrentPublishPreservesWinner(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "episode.mp4")
	start := make(chan struct{})
	type result struct {
		source string
		err    error
	}
	done := make(chan result, 2)
	for _, name := range []string{"first", "second"} {
		source := filepath.Join(dir, name)
		if err := os.WriteFile(source, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		go func() {
			<-start
			done <- result{source, PublishFile(source, dest)}
		}()
	}
	close(start)
	winner, loser := <-done, <-done
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || !errors.Is(loser.err, os.ErrExist) {
		t.Fatalf("publish errors = %v and %v", winner.err, loser.err)
	}
	if _, err := os.Stat(winner.source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("winning source after move: %v", err)
	}
	for path, want := range map[string]string{dest: winner.source, loser.source: loser.source} {
		if data, err := os.ReadFile(path); err != nil || string(data) != filepath.Base(want) {
			t.Fatalf("read %s = %q, %v, want %q", path, data, err, filepath.Base(want))
		}
	}
}
