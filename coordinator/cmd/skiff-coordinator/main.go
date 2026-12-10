// Command skiff-coordinator owns the cluster lifecycle and internal adapter codec.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"coordinator/internal/lifecycle"
	"coordinator/internal/protocol"
	"coordinator/internal/store"
)

var buildVersion = "unknown"
var gitCommit = "unknown"
var buildTime = "unknown"

func run(args []string, out, diagnostics io.Writer) int {
	if len(args) > 0 && args[0] == "run" {
		return start(args[1:], out, diagnostics)
	}
	if len(args) == 2 && args[0] == "recover-cleanup" {
		s, err := store.Open(filepath.Join(os.Getenv("HOME"), ".skiff"), args[1])
		if err == nil {
			defer s.Close()
			err = s.RecoverCleanup()
		}
		if err != nil {
			fmt.Fprintln(diagnostics, "Cleanup recovery:", err)
			return 1
		}
		return 0
	}
	if len(args) == 1 && args[0] == "version" {
		if e := json.NewEncoder(out).Encode(struct {
			Version    string `json:"version"`
			Commit     string `json:"git_commit"`
			Built      string `json:"build_time"`
			Protocol   int    `json:"protocol"`
			Acceptance int    `json:"acceptance_gates"`
			OS         string `json:"os"`
			Arch       string `json:"arch"`
		}{buildVersion, gitCommit, buildTime, protocol.Version, 1, runtime.GOOS, runtime.GOARCH}); e != nil {
			return 1
		}
		return 0
	}
	if (len(args) == 3 || len(args) == 4) && args[0] == "compatible" {
		if args[1] != buildVersion || args[2] != strconv.Itoa(protocol.Version) || (len(args) == 4 && (runtime.GOOS != "linux" || args[3] != runtime.GOARCH)) {
			fmt.Fprintln(diagnostics, "coordinator version/protocol mismatch or incompatible architecture; extract tools from the matching image")
			return 2
		}
		return 0
	}
	if len(args) == 4 && args[0] == "adapter-validate" {
		f, e := os.Open(args[1])
		if e != nil {
			fmt.Fprintln(diagnostics, e)
			return 2
		}
		action, e := protocol.DecodeAction(f)
		f.Close()
		if e != nil || string(action.Kind) != args[2] || action.Node != args[3] || action.Generation != os.Getenv("SKIFF_JOB_INSTANCE") {
			fmt.Fprintln(diagnostics, "adapter action does not match invocation")
			return 2
		}
		return 0
	}
	if len(args) < 1 || args[0] != "adapter-result" {
		fmt.Fprintln(diagnostics, "supported commands: run, recover-cleanup, version, compatible, adapter-validate, adapter-result")
		return 2
	}
	if len(args) != 4 && len(args) != 5 && len(args) != 6 {
		fmt.Fprintln(diagnostics, "adapter-result ACTION_FILE OUTCOME EXIT_STATUS [MACHINE_OUTPUT [BUBBLE_ID]]")
		return 2
	}
	f, e := os.Open(args[1])
	if e != nil {
		fmt.Fprintln(diagnostics, e)
		return 2
	}
	action, e := protocol.DecodeAction(f)
	f.Close()
	if e != nil {
		fmt.Fprintln(diagnostics, e)
		return 2
	}
	code, e := strconv.Atoi(args[3])
	if e != nil {
		fmt.Fprintln(diagnostics, "invalid adapter status")
		return 2
	}
	m := protocol.Message{Version: protocol.Version, Result: lifecycle.Result{Action: action, Outcome: lifecycle.Outcome(args[2]), ExitCode: code}}
	if len(args) >= 5 && m.Result.Outcome == lifecycle.Success {
		f, e := os.Open(args[4])
		if e != nil {
			fmt.Fprintln(diagnostics, e)
			return 2
		}
		raw, e := io.ReadAll(io.LimitReader(f, protocol.MaxMessageBytes+1))
		f.Close()
		if e != nil {
			fmt.Fprintln(diagnostics, e)
			return 2
		}
		if action.Kind == lifecycle.InspectCleanup || action.Kind == lifecycle.Sweep {
			bubble := 0
			if len(args) == 6 {
				bubble, e = strconv.Atoi(args[5])
			}
			if e == nil && bubble > 0 {
				m.Ack, e = protocol.ParseAcknowledgement(raw, action, bubble)
			} else {
				e = fmt.Errorf("missing bubble identity")
			}
		} else {
			m.Payload, e = protocol.ParseProbe(raw, action.Kind)
		}
		if e != nil {
			m.Result.Outcome = lifecycle.Failure
			if action.Kind == lifecycle.InspectCleanup || action.Kind == lifecycle.Sweep {
				m.Result.Outcome = lifecycle.Unknown
			}
			m.Result.ExitCode = 1
			m.Result.Detail = e.Error()
		}
	}
	if e := protocol.EncodeMessage(out, m); e != nil {
		fmt.Fprintln(diagnostics, e)
		return 2
	}
	return 0
}
func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }
