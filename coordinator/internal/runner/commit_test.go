package runner

import (
	"context"
	"errors"
	"testing"
)

func TestStopLinearizesAfterEnteredCommitAndRejectsLaterCommit(t *testing.T) {
	var g CommitGate
	entered, release, completed, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(completed)
		if e := g.Commit(func() error { close(entered); <-release; return nil }); e != nil {
			t.Error(e)
		}
	}()
	<-entered
	go func() { g.Stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stop accepted while commit could still publish")
	default:
	}
	close(release)
	<-completed
	<-stopped
	called := false
	if e := g.Commit(func() error { called = true; return nil }); !errors.Is(e, context.Canceled) || called {
		t.Fatal("late commit executed", e)
	}
}
