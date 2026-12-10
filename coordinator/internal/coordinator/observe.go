package coordinator

import (
	"coordinator/internal/lifecycle"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func (r *runtime) job() string        { return strings.SplitN(r.cfg.Generation, "-", 2)[0] }
func (r *runtime) recordPath() string { return filepath.Join(r.cfg.StateDir, "launcher/cluster") }
func (r *runtime) leasePath() string {
	return filepath.Join(r.cfg.StateDir, "launcher", r.job()+".lease")
}
func (r *runtime) leaseInterval() time.Duration {
	n, e := strconv.Atoi(env("SKIFF_LEASE_INTERVAL", "5"))
	if e != nil || n < 1 || n > 3600 {
		n = 5
	}
	return time.Duration(n) * time.Second
}
func (r *runtime) renewLease() error {
	f, e := r.fs.OpenFile("launcher/"+r.job()+".lease", os.O_CREATE|os.O_TRUNC|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if e != nil {
		return e
	}
	_, e = f.WriteString(strconv.FormatInt(time.Now().Unix(), 10) + "\n")
	closeErr := f.Close()
	if e != nil {
		return e
	}
	return closeErr
}
func (r *runtime) createRecord() error {
	if e := r.fs.MkdirAll("launcher", 0700); e != nil {
		return e
	}

	host, e := os.Hostname()
	if e != nil {
		return e
	}
	output, _ := os.Readlink("/proc/self/fd/1")
	token := make([]byte, 8)
	if _, e = rand.Read(token); e != nil {
		return e
	}
	tmp := fmt.Sprintf("launcher/.record-%x", token)
	f, e := r.fs.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer r.fs.Remove(tmp)
	_, e = fmt.Fprintf(f, "job=%s\ngeneration=%s\nhost=%s\npid=%d\nnodes=%s\noutput=%s\nstarted=%s\n", r.job(), r.cfg.Generation, host, os.Getpid(), strings.Join(r.cfg.Nodes, " "), output, time.Now().Format("2006-01-02T15:04:05-0700"))
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	if e = r.fs.Link(tmp, "launcher/cluster"); e != nil {
		return fmt.Errorf("another cluster has a launcher record: %w", e)
	}
	r.record = true
	return r.renewLease()
}
func (r *runtime) finishRecord() {
	if !r.record {
		return
	}
	b, e := r.readMetadata("launcher/cluster")
	if e == nil && strings.Contains(string(b), "\ngeneration="+r.cfg.Generation+"\n") {
		r.fs.Remove("launcher/cluster")
		r.fs.Remove("launcher/" + r.job() + ".lease")
		for i, node := range r.cfg.Nodes {
			if !r.live[node] {
				continue
			}
			for _, suffix := range []string{"pid", "out"} {
				name := fmt.Sprintf("launcher/%s.bubble%d.%s", r.job(), i+1, suffix)
				if r.keepOutput {
					if suffix == "out" {
						if _, e := r.fs.Stat(name); e == nil {
							fmt.Fprintln(r.out, "The bubbles' own output is kept in "+filepath.Join(r.cfg.StateDir, "launcher", r.job()+".bubble*.out")+" (remove it when done)")
						}
					}
					continue
				}
				r.fs.Remove(name)
			}
		}
	}
}
func (r *runtime) cause(detail string, code int) {
	dir := "job-results"
	if r.fs.MkdirAll(dir, 0700) != nil {
		return
	}
	f, e := r.fs.OpenFile(filepath.Join(dir, r.job()+".cause"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return
	}
	defer f.Close()
	if detail == "node preflight failed" {
		fmt.Fprintf(r.err, "ERROR: %d node(s) cannot run Skiff; nothing was started.\n", r.failedChecks)
	}
	host, _ := os.Hostname()
	process := "the supervisor of job " + r.job()
	if strings.HasPrefix(detail, "bubble exited: ") {
		process = "the process of the bubble on " + strings.TrimPrefix(detail, "bubble exited: ")
	}
	fmt.Fprintf(f, "time:     %s\nhost:     %s\nprocess:  %s\nobserved: %s\ndetail:   coordinator generation %s, exit %d\n", time.Now().Format("2006-01-02T15:04:05-0700"), host, process, detail, r.cfg.Generation, code)
	fmt.Fprintf(r.err, "Shutdown cause: %s (exit %d)\n", detail, code)
}
func (r *runtime) writeExit(code int) { r.writeStatus("exit", strconv.Itoa(code)) }
func (r *runtime) writeStatus(suffix, payload string) {
	dir := "job-results"
	if r.fs.MkdirAll(dir, 0700) != nil {
		return
	}
	token := make([]byte, 8)
	if _, e := rand.Read(token); e != nil {
		return
	}
	name := fmt.Sprintf("job-results/.exit-%x", token)
	f, e := r.fs.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return
	}
	defer r.fs.Remove(name)
	fmt.Fprintln(f, payload)
	if f.Close() == nil {
		r.fs.Rename(name, filepath.Join(dir, r.job()+"."+suffix))
	}
}
func (r *runtime) timing(event, detail string) {
	if os.Getenv("SKIFF_TIMING") != "1" {
		return
	}
	now := time.Now()
	host, _ := os.Hostname()
	if r.timed == nil {
		dir := filepath.Join("job-results", r.job()+".timings")
		if r.fs.MkdirAll(dir, 0700) != nil {
			return
		}
		f, e := r.fs.OpenFile(filepath.Join(dir, fmt.Sprintf("host-supervisor-%s-%d.tsv", host, os.Getpid())), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return
		}
		r.timed = f
		fmt.Fprintln(f, "schema\tepoch_ns\tutc\tevent\trole\thost\tpid\tjob_id\tbubble_id\tdetail")
	}
	detail = strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(detail)
	fmt.Fprintf(r.timed, "1\t%d\t%s\t%s\tsupervisor\t%s\t%d\t%s\t\t%s\n", now.UnixNano(), now.UTC().Format("2006-01-02T15:04:05.000000000Z"), event, host, os.Getpid(), r.job(), detail)
	fmt.Fprintf(r.out, "SKIFF_STARTUP event=%s epoch_ns=%d role=supervisor node=%s\n", event, now.UnixNano(), host)
}

func (r *runtime) actionTiming(a lifecycle.Action) {
	switch a.Kind {
	case lifecycle.DiscoverController:
		r.timing("controller_network_probe_started", "node="+a.Node)
	case lifecycle.ProbeRoute:
		r.timing("node_network_probe_started", "node="+a.Node)
	case lifecycle.CheckNode:
		if !r.checkStarted {
			r.checkStarted = true
			r.timing("node_preflight_started", fmt.Sprintf("mode=full nodes=%d concurrency=%d", len(r.cfg.Nodes), r.cfg.Concurrency))
		}
		r.timing("node_check_started", "node="+a.Node)
	case lifecycle.AcquireOwnership:
		if r.checkStarted {
			// Only the reducer can cross this barrier after all checks passed.
			r.timing("node_preflight_finished", "mode=full")
		}
	case lifecycle.Launch:
		bubble, _ := r.builder.Bubble(a.Node)
		if bubble == 1 {
			fmt.Fprintln(r.out, "Starting Controller on "+a.Node+"...")
			r.timing("controller_launch_started", "node="+a.Node+" bubble=1")
		} else {
			if !r.workerStarted {
				r.workerStarted = true
				r.timing("worker_launch_started", "")
			}
			fmt.Fprintf(r.out, "Starting Node on %s (Bubble ID %d)...\n", a.Node, bubble)
			r.timing("worker_launch_node_started", fmt.Sprintf("node=%s bubble=%d", a.Node, bubble))
		}
	case lifecycle.InspectCleanup:
		if !r.waitMarked {
			all := true
			for _, h := range r.registry.Handles() {
				if h.Managed() && !h.Finished() {
					all = false
				}
			}
			if all {
				r.waitMarked = true
				r.timing("bubble_wait_finished", "")
			}
		}
	}
}

func (r *runtime) readMetadata(name string) ([]byte, error) {
	f, e := r.fs.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if e == nil && len(b) > 1<<20 {
		e = fmt.Errorf("metadata exceeds 1 MiB")
	}
	return b, e
}

// Record decision-bearing events in receipt order. Empty healthy clock ticks
// have no actions and are omitted; later event timestamps retain elapsed time.
func (r *runtime) recordEvent(before, after lifecycle.Phase, event lifecycle.Event, actions []lifecycle.Action) {
	if event.Type == lifecycle.Tick && before == after && len(actions) == 0 {
		return
	}
	if !r.traceAttempted {
		r.traceAttempted = true
		if e := r.fs.MkdirAll("job-results", 0700); e != nil {
			fmt.Fprintln(r.err, "cannot create coordinator event journal:", e)
			return
		}
		f, e := r.fs.OpenFile("job-results/"+r.cfg.Generation+".events.jsonl", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			fmt.Fprintln(r.err, "cannot create coordinator event journal:", e)
			return
		}
		r.trace = f
	}
	if r.trace == nil {
		return
	}
	row := struct {
		Schema  int                `json:"schema"`
		Before  lifecycle.Phase    `json:"before"`
		After   lifecycle.Phase    `json:"after"`
		Event   lifecycle.Event    `json:"event"`
		Actions []lifecycle.Action `json:"issued"`
	}{1, before, after, event, actions}
	if e := json.NewEncoder(r.trace).Encode(row); e != nil {
		fmt.Fprintln(r.err, "coordinator event journal write failed:", e)
		r.trace.Close()
		r.trace = nil
	}
}
