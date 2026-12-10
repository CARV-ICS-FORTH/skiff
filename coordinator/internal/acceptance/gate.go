// Package acceptance provides explicit, generation-fenced validation hooks.
// An unset control directory has no effect on normal startup.
package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"coordinator/internal/lifecycle"
)

type Config struct {
	Version     int    `json:"version"`
	Generation  string `json:"generation"`
	LaunchNode  string `json:"hold_launch_node"`
	UnknownNode string `json:"unknown_cleanup_node"`
}
type Control struct {
	root   *os.Root
	config Config
}

func Open(path, generation string, nodes []string) (*Control, error) {
	if path == "" {
		return nil, nil
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, fmt.Errorf("acceptance directory must be absolute and clean")
	}
	root, e := os.OpenRoot(path)
	if e != nil {
		return nil, e
	}
	fail := func(e error) (*Control, error) { root.Close(); return nil, e }
	info, e := root.Stat(".")
	if e != nil {
		return fail(e)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || info.Mode().Perm()&0077 != 0 {
		return fail(fmt.Errorf("acceptance directory must be private and UID-owned"))
	}
	f, e := root.OpenFile("config.json", os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if e != nil {
		return fail(e)
	}
	defer f.Close()
	if info, e := f.Stat(); e != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return fail(fmt.Errorf("invalid acceptance configuration file"))
	}
	d := json.NewDecoder(io.LimitReader(f, 4097))
	d.DisallowUnknownFields()
	var c Config
	if e = d.Decode(&c); e != nil {
		return fail(e)
	}
	var extra any
	if e = d.Decode(&extra); e != io.EOF {
		return fail(fmt.Errorf("invalid acceptance configuration tail"))
	}
	if c.Version != 1 || c.Generation != generation {
		return fail(fmt.Errorf("acceptance configuration generation/version mismatch"))
	}
	valid := func(n string) bool {
		if n == "" {
			return true
		}
		for _, v := range nodes {
			if n == v {
				return true
			}
		}
		return false
	}
	if !valid(c.LaunchNode) || !valid(c.UnknownNode) {
		return fail(fmt.Errorf("acceptance target is outside allocation"))
	}
	return &Control{root: root, config: c}, nil
}
func (c *Control) Close() {
	if c != nil {
		c.root.Close()
	}
}
func (c *Control) record(name string, a lifecycle.Action) error {
	tmp := fmt.Sprintf(".%s-%d", name, a.ID)
	f, e := c.root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	e = json.NewEncoder(f).Encode(a)
	closeErr := f.Close()
	defer c.root.Remove(tmp)
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	return c.root.Link(tmp, name)
}

// BeforeLaunch runs before Registry.Start: cancellation certifies no child was
// created, while other nodes continue their unmodified production launch path.
func (c *Control) BeforeLaunch(ctx context.Context, a lifecycle.Action) error {
	if c == nil || a.Kind != lifecycle.Launch || a.Node != c.config.LaunchNode {
		return nil
	}
	if e := c.record("launch-held.json", a); e != nil {
		return e
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		f, e := c.root.OpenFile("release", os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if e == nil {
			b, err := io.ReadAll(io.LimitReader(f, 128))
			f.Close()
			if err != nil {
				return err
			}
			if string(b) != a.Generation+"\n" {
				return fmt.Errorf("acceptance release generation mismatch")
			}
			return c.record("launch-released.json", a)
		}
		if !os.IsNotExist(e) {
			return e
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
func (c *Control) UnknownCleanup(a lifecycle.Action) (bool, error) {
	if c == nil || a.Node != c.config.UnknownNode || (a.Kind != lifecycle.InspectCleanup && a.Kind != lifecycle.Sweep) {
		return false, nil
	}
	return true, c.record(string(a.Kind)+"-unavailable.json", a)
}
