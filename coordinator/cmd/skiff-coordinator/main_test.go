package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coordinator/internal/lifecycle"
	"coordinator/internal/protocol"
)

func TestBuildIdentityAndCompatibility(t *testing.T) {
	var out, diagnostics bytes.Buffer
	if code := run([]string{"version"}, &out, &diagnostics); code != 0 {
		t.Fatal(code)
	}
	var identity struct {
		Version  string `json:"version"`
		Commit   string `json:"git_commit"`
		Protocol int    `json:"protocol"`
		OS       string `json:"os"`
		Arch     string `json:"arch"`
	}
	if e := json.Unmarshal(out.Bytes(), &identity); e != nil || identity.Version != buildVersion || identity.Commit != gitCommit || identity.Protocol != protocol.Version || identity.OS != "linux" || identity.Arch == "" {
		t.Fatal(identity, e)
	}
	for _, c := range []struct {
		args []string
		want int
	}{
		{[]string{"compatible", buildVersion, "1"}, 0},
		{[]string{"compatible", "different-version", "1"}, 2},
		{[]string{"compatible", buildVersion, "999"}, 2},
		{[]string{"compatible", buildVersion, "1", "wrong-architecture"}, 2},
	} {
		if got := run(c.args, &out, &diagnostics); got != c.want {
			t.Fatal(c.args, got)
		}
	}
}

func TestRunReportsInvalidStartupSettings(t *testing.T) {
	for _, setting := range []struct {
		name, limits, tooLarge string
	}{
		{"SKIFF_STARTUP_CONCURRENCY", "1–64", "65"},
		{"SKIFF_BOOTSTRAP_TIMEOUT", "1–9999 seconds", "10000"},
		{"SKIFF_IMAGE_PREPARE_TIMEOUT", "1–86400 seconds", "86401"},
	} {
		t.Setenv(setting.name, "")
		for _, value := range []string{"bad", "0", setting.tooLarge} {
			t.Run(setting.name+"/"+value, func(t *testing.T) {
				t.Setenv(setting.name, value)
				var out, diagnostics bytes.Buffer
				code := run([]string{"run", "/skiff.sh", "local", "7001-1234abcd", "controller"}, &out, &diagnostics)
				want := setting.name + " must be " + setting.limits
				if code != 2 || out.Len() != 0 || strings.TrimSpace(diagnostics.String()) != want {
					t.Fatalf("exit %d, stdout %q, diagnostics %q, want exit 2 with %q", code, out.String(), diagnostics.String(), want)
				}
			})
		}
	}
}

func TestCodecAndRunRequiresConfiguration(t *testing.T) {
	var out, errout bytes.Buffer
	if code := run([]string{"run"}, &out, &errout); code != 2 || out.Len() != 0 {
		t.Fatal("run accepted missing configuration", code)
	}
	a := lifecycle.Action{ID: 1, Generation: "7001-1234abcd", Node: "node-a", Kind: lifecycle.InspectCleanup, Deadline: time.Second}
	b, e := json.Marshal(protocol.ActionRequest{Version: 1, Action: a})
	if e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "action.json")
	raw := filepath.Join(dir, "ack")
	if e := os.WriteFile(path, b, 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(raw, []byte("7001-1234abcd 2 node-a\n"), 0600); e != nil {
		t.Fatal(e)
	}
	out.Reset()
	errout.Reset()
	if code := run([]string{"adapter-result", path, "success", "0", raw, "2"}, &out, &errout); code != 0 {
		t.Fatal(code, errout.String())
	}
	m, e := protocol.DecodeMessage(&out, a)
	if e != nil || m.Ack == nil || m.Ack.Bubble != 2 {
		t.Fatal(m, e)
	}
	// A zero wrapper exit is insufficient when evidence is absent/mismatched.
	if e := os.WriteFile(raw, []byte("7002-ffffffff 2 node-a\n"), 0600); e != nil {
		t.Fatal(e)
	}
	out.Reset()
	if code := run([]string{"adapter-result", path, "success", "0", raw, "2"}, &out, &errout); code != 0 {
		t.Fatal(code)
	}
	m, e = protocol.DecodeMessage(&out, a)
	if e != nil || m.Result.Outcome != lifecycle.Unknown {
		t.Fatal("stale evidence accepted", m, e)
	}
	t.Setenv("SKIFF_JOB_INSTANCE", a.Generation)
	if code := run([]string{"adapter-validate", path, string(a.Kind), a.Node}, &out, &errout); code != 0 {
		t.Fatal(code)
	}
	if code := run([]string{"adapter-validate", path, string(a.Kind), "other"}, &out, &errout); code != 2 {
		t.Fatal("forged invocation accepted")
	}
	out.Reset()
	if code := run([]string{"adapter-result", path, "success", "0"}, &out, &errout); code != 2 || out.Len() != 0 {
		t.Fatal("cleanup status without evidence accepted")
	}
	if !strings.Contains(errout.String(), "acknowledgement") {
		t.Fatal(errout.String())
	}
}
