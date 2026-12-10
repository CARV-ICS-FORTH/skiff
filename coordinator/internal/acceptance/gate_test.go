package acceptance

import (
	"context"
	"coordinator/internal/lifecycle"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func setup(t *testing.T, cfg Config) (string, *Control) {
	t.Helper()
	dir := t.TempDir()
	os.Chmod(dir, 0700)
	b, _ := json.Marshal(cfg)
	if e := os.WriteFile(filepath.Join(dir, "config.json"), b, 0600); e != nil {
		t.Fatal(e)
	}
	c, e := Open(dir, "7001-1234abcd", []string{"controller", "worker"})
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(c.Close)
	return dir, c
}
func TestGateReleaseAndCancellation(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(map[bool]string{true: "cancel", false: "release"}[cancelled], func(t *testing.T) {
			dir, c := setup(t, Config{Version: 1, Generation: "7001-1234abcd", LaunchNode: "controller"})
			a := lifecycle.Action{Generation: "7001-1234abcd", ID: 4, Kind: lifecycle.Launch, Node: "controller"}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- c.BeforeLaunch(ctx, a) }()
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for {
				if _, e := os.Stat(filepath.Join(dir, "launch-held.json")); e == nil {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("gate not reached")
				case <-tick.C:
				}
			}
			select {
			case e := <-done:
				t.Fatal("gate did not hold", e)
			default:
			}
			if cancelled {
				cancel()
			} else {
				if e := os.WriteFile(filepath.Join(dir, "release.tmp"), []byte(a.Generation+"\n"), 0600); e != nil {
					t.Fatal(e)
				}
				if e := os.Rename(filepath.Join(dir, "release.tmp"), filepath.Join(dir, "release")); e != nil {
					t.Fatal(e)
				}
			}
			select {
			case e := <-done:
				if (e != nil) != cancelled {
					t.Fatal(e)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("gate did not finish")
			}
		})
	}
}
func TestFencingAndUnknownInspection(t *testing.T) {
	dir, c := setup(t, Config{Version: 1, Generation: "7001-1234abcd", UnknownNode: "worker"})
	if _, e := Open(dir, "7001-ffffffff", []string{"worker"}); e == nil {
		t.Fatal("stale control accepted")
	}
	for _, kind := range []lifecycle.Kind{lifecycle.InspectCleanup, lifecycle.Sweep} {
		a := lifecycle.Action{Generation: "7001-1234abcd", ID: 7, Kind: kind, Node: "controller"}
		if hit, e := c.UnknownCleanup(a); hit || e != nil {
			t.Fatal("fault crossed node boundary", hit, e)
		}
		a.Node = "worker"
		if hit, e := c.UnknownCleanup(a); !hit || e != nil {
			t.Fatal(hit, e)
		}
		if _, e := os.Stat(filepath.Join(dir, string(kind)+"-unavailable.json")); e != nil {
			t.Fatal(e)
		}
	}
	var none *Control
	if e := none.BeforeLaunch(context.Background(), lifecycle.Action{}); e != nil {
		t.Fatal(e)
	}
	if hit, e := none.UnknownCleanup(lifecycle.Action{}); hit || e != nil {
		t.Fatal("disabled hooks had effects")
	}
}
