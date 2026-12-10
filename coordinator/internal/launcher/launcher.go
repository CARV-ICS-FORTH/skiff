// Package launcher builds argv/env for the existing node commands. It never
// infers remote cleanup from a local transport's exit status.
package launcher

import (
	"fmt"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"coordinator/internal/lifecycle"
	"coordinator/internal/protocol"
	"coordinator/internal/runner"
)

type Builder struct {
	Config              protocol.Config
	Dispatcher, Encoder string
	Environment         []string
	ControllerIP        string
}

func trusted(path, installed string) error {
	if installed != "" {
		var e error
		installed, e = filepath.EvalSymlinks(installed)
		if e != nil || !filepath.IsAbs(installed) {
			installed = ""
		}
	}
	for _, p := range []string{path, filepath.Dir(path)} {
		info, e := os.Stat(p)
		if e != nil {
			return e
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || info.Mode().Perm()&0002 != 0 {
			return fmt.Errorf("untrusted adapter path: %s", p)
		}
		// Match the existing Slurm lookup's explicit EasyBuild-module trust.
		// Canonical containment avoids treating a sibling prefix or an escaping
		// symlink as part of the installation. World-writable paths still fail.
		real, e := filepath.EvalSymlinks(p)
		if e != nil {
			return e
		}
		if installed != "" && (real == installed || strings.HasPrefix(real, installed+string(filepath.Separator))) {
			continue
		}
		if int(stat.Uid) != os.Geteuid() && stat.Uid != 0 {
			return fmt.Errorf("untrusted adapter owner: %s", p)
		}
		if info.Mode().Perm()&0020 != 0 {
			group, e := user.LookupGroupId(strconv.FormatUint(uint64(stat.Gid), 10))
			if e != nil {
				return e
			}
			owner, e := user.LookupId(strconv.FormatUint(uint64(stat.Uid), 10))
			if e != nil {
				return e
			}
			if group.Name != owner.Username {
				return fmt.Errorf("adapter path is writable by a shared group")
			}
		}
	}
	return nil
}
func (b Builder) Bubble(node string) (int, error) {
	for i, n := range b.Config.Nodes {
		if n == node {
			return i + 1, nil
		}
	}
	return 0, fmt.Errorf("node not in allocation")
}
func (b Builder) Build(a lifecycle.Action, actionFile string) (runner.Spec, error) {
	if e := b.Config.Validate(); e != nil {
		return runner.Spec{}, e
	}
	if a.Generation != b.Config.Generation {
		return runner.Spec{}, fmt.Errorf("action generation mismatch")
	}
	bubble, e := b.Bubble(a.Node)
	if a.Node == "" && (a.Kind == lifecycle.ResolveNetwork || a.Kind == lifecycle.PrepareImages) {
		bubble, e = 1, nil
	}
	if e != nil {
		return runner.Spec{}, e
	}
	env := b.Environment
	if env == nil {
		env = os.Environ()
	}
	installed := ""
	for _, item := range env {
		if v, ok := strings.CutPrefix(item, "EBROOTSKIFF="); ok {
			installed = v
		}
	}
	paths := []string{b.Dispatcher, b.Encoder, b.Config.ScriptPath}
	if b.Config.Launcher == "slurm" {
		paths = append(paths, filepath.Join(filepath.Dir(b.Config.ScriptPath), "skiff.slurm"))
	}
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return runner.Spec{}, fmt.Errorf("adapter paths must be absolute")
		}
		if info, e := os.Stat(p); e != nil || !info.Mode().IsRegular() {
			return runner.Spec{}, fmt.Errorf("adapter must be a regular file: %s", p)
		}
		if e := trusted(p, installed); e != nil {
			return runner.Spec{}, e
		}
	}
	if !filepath.IsAbs(actionFile) {
		return runner.Spec{}, fmt.Errorf("action file must be absolute")
	}
	f, e := os.Open(actionFile)
	if e != nil {
		return runner.Spec{}, e
	}
	actual, e := protocol.DecodeAction(f)
	f.Close()
	if e != nil {
		return runner.Spec{}, e
	}
	if actual != a {
		return runner.Spec{}, fmt.Errorf("action file mismatch")
	}
	switch a.Kind {
	case lifecycle.ResolveNetwork, lifecycle.PrepareImages, lifecycle.DiscoverController, lifecycle.ProbeRoute, lifecycle.CheckNode, lifecycle.Launch, lifecycle.StopNode, lifecycle.InspectCleanup, lifecycle.Sweep:
	default:
		return runner.Spec{}, fmt.Errorf("unsupported launcher action")
	}
	args := []string{b.Dispatcher, b.Config.ScriptPath, b.Config.Launcher, a.Node, strconv.Itoa(bubble), string(a.Kind)}
	if a.Kind == lifecycle.ProbeRoute {
		ip, e := netip.ParseAddr(b.ControllerIP)
		if e != nil || !ip.Is4() {
			return runner.Spec{}, fmt.Errorf("controller IPv4 required for route probe")
		}
		args = append(args, b.ControllerIP)
	}
	values := make(map[string]string)
	order := []string{}
	set := func(k, v string) {
		if _, ok := values[k]; !ok {
			order = append(order, k)
		}
		values[k] = v
	}
	for _, item := range env {
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		allowed := k == "HOME" || k == "PATH" || k == "USER" || k == "LOGNAME" || k == "LANG" || k == "TZ" || strings.HasPrefix(k, "LC_") || strings.HasPrefix(k, "SKIFF_") || k == "CONTROLLER_IP" || k == "PLAID_PPROF_SOCKET"
		if b.Config.Launcher == "ssh" && k == "SSH_AUTH_SOCK" {
			// The local SSH client needs the agent. _skiff_ssh sends only
			// Skiff settings to the remote command.
			allowed = true
		}
		if b.Config.Launcher == "slurm" {
			allowed = allowed || strings.HasPrefix(k, "SLURM_") || strings.HasPrefix(k, "SRUN_") || strings.HasPrefix(k, "SBATCH_")
		}
		if allowed {
			set(k, v)
		}
	}
	set("SKIFF_JOB_INSTANCE", b.Config.Generation)
	set("SKIFF_JOB_ID", strings.SplitN(b.Config.Generation, "-", 2)[0])
	set("SKIFF_COORDINATOR_BIN", b.Encoder)
	set("SKIFF_COORDINATOR_ACTION", actionFile)
	set("SKIFF_COORDINATOR_STATE", b.Config.StateDir)
	set("SKIFF_TMP_DIR", b.Config.ScratchDir)
	set("SKIFF_PREFLIGHT", map[bool]string{true: "full", false: "off"}[b.Config.FullPreflight])
	if b.ControllerIP != "" {
		set("CONTROLLER_IP", b.ControllerIP)
	}
	mode := runner.OneShot
	if a.Kind == lifecycle.Launch {
		mode = runner.Managed
	}
	result := runner.Spec{Path: "bash", Args: args, Mode: mode}
	for _, k := range order {
		result.Env = append(result.Env, k+"="+values[k])
	}
	return result, nil
}

// Decode checks evidence independently of the wrapper status, including the
// bubble index derived from the allocation rather than from adapter input.
func (b Builder) Decode(raw []byte, a lifecycle.Action) (protocol.Message, error) {
	m, e := protocol.DecodeMessage(strings.NewReader(string(raw)), a)
	if e != nil {
		return protocol.Message{}, e
	}
	if m.Ack != nil {
		bubble, e := b.Bubble(a.Node)
		if e != nil || m.Ack.Bubble != bubble {
			return protocol.Message{}, fmt.Errorf("acknowledgement bubble mismatch")
		}
	}
	return m, nil
}
