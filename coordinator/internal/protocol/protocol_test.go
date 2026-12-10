package protocol

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"coordinator/internal/lifecycle"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func fixtureConfig(t *testing.T) Config {
	t.Helper()
	c, err := DecodeConfig(bytes.NewReader(fixture(t, "config-v1.json")))
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func fixtureAction() lifecycle.Action {
	return lifecycle.Action{ID: 2, Generation: "7001-1234abcd", Node: "controller", Kind: lifecycle.DiscoverController, Deadline: 30 * time.Second}
}

func TestConfigurationFixtureAndRoundTrip(t *testing.T) {
	c := fixtureConfig(t)
	model := c.Lifecycle()
	if model.Concurrency != 2 || model.BootstrapTimeout != 300*time.Second || model.PollInterval != time.Second {
		t.Fatal(model)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeConfig(bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
	model.Nodes[0] = "changed"
	if c.Nodes[0] == "changed" {
		t.Fatal("model aliases wire configuration")
	}
}

func TestInvalidConfiguration(t *testing.T) {
	cases := map[string]func(*Config){
		"version":          func(c *Config) { c.Version = 2 },
		"generation":       func(c *Config) { c.Generation = "other" },
		"launcher":         func(c *Config) { c.Launcher = "shell" },
		"local nodes":      func(c *Config) { c.Launcher = "local" },
		"duplicate nodes":  func(c *Config) { c.Nodes = []string{"same", "same"} },
		"empty nodes":      func(c *Config) { c.Nodes = nil },
		"option as node":   func(c *Config) { c.Nodes[0] = "-oProxyCommand=command" },
		"node newline":     func(c *Config) { c.Nodes[0] = "host\nother" },
		"concurrency zero": func(c *Config) { c.Concurrency = 0 },
		"concurrency high": func(c *Config) { c.Concurrency = 65 },
		"relative state":   func(c *Config) { c.StateDir = "state" },
		"root scratch":     func(c *Config) { c.ScratchDir = "/" },
		"traversal":        func(c *Config) { c.ScriptPath = "/srv/../script" },
		"path nul":         func(c *Config) { c.StateDir = "/srv/\x00state" },
		"timeout zero":     func(c *Config) { c.OperationTimeoutSeconds = 0 },
		"timeout overflow": func(c *Config) { c.CleanupTimeoutSeconds = int(^uint(0) >> 1) },
		"bootstrap high":   func(c *Config) { c.BootstrapTimeoutSeconds = 10000 },
		"poll zero":        func(c *Config) { c.PollIntervalMilliseconds = 0 },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			c := fixtureConfig(t)
			change(&c)
			b, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeConfig(bytes.NewReader(b)); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
}

func TestStrictJSON(t *testing.T) {
	valid := string(fixture(t, "config-v1.json"))
	cases := map[string]string{
		"unknown field":   strings.Replace(valid, `"version": 1`, `"unknown": 1, "version": 1`, 1),
		"duplicate field": strings.Replace(valid, `"version": 1`, `"version": 2, "version": 1`, 1),
		"case alias":      strings.Replace(valid, `"version": 1`, `"Version": 2, "version": 1`, 1),
		"concatenated":    valid + valid,
		"truncated":       valid[:len(valid)/2],
		"null":            "null",
		"oversized":       strings.Repeat(" ", MaxMessageBytes+1),
		"deeply nested":   strings.Repeat("[", 40) + "0" + strings.Repeat("]", 40),
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeConfig(strings.NewReader(input)); err == nil {
				t.Fatal("invalid JSON accepted")
			}
		})
	}
}

func TestProbeResultFixture(t *testing.T) {
	m, err := DecodeMessage(bytes.NewReader(fixture(t, "probe-v1.json")), fixtureAction())
	if err != nil {
		t.Fatal(err)
	}
	if m.Payload.IP != "192.0.2.10" || m.Result.Outcome != lifecycle.Success {
		t.Fatal(m)
	}
}

func TestResultIdentityAndPayload(t *testing.T) {
	valid := fixture(t, "probe-v1.json")
	cases := map[string]func(*Message){
		"version":               func(m *Message) { m.Version = 2 },
		"generation":            func(m *Message) { m.Result.Action.Generation = "7002-ffffffff" },
		"operation":             func(m *Message) { m.Result.Action.ID++ },
		"node":                  func(m *Message) { m.Result.Action.Node = "another" },
		"kind":                  func(m *Message) { m.Result.Action.Kind = lifecycle.ProbeRoute },
		"deadline":              func(m *Message) { m.Result.Action.Deadline++ },
		"outcome":               func(m *Message) { m.Result.Outcome = "ready" },
		"pending operation":     func(m *Message) { m.Result.Outcome = lifecycle.Pending },
		"not started operation": func(m *Message) { m.Result.Outcome = lifecycle.NotStarted },
		"exit status":           func(m *Message) { m.Result.ExitCode = 256 },
		"nonzero success":       func(m *Message) { m.Result.ExitCode = 1 },
		"missing payload":       func(m *Message) { m.Payload = nil },
		"invalid IP":            func(m *Message) { m.Payload.IP = "not-an-IP" },
		"device control":        func(m *Message) { m.Payload.Device = "eth0\n" },
		"invalid MTU":           func(m *Message) { m.Payload.MTU = 0 },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			var m Message
			if err := json.Unmarshal(valid, &m); err != nil {
				t.Fatal(err)
			}
			change(&m)
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeMessage(bytes.NewReader(b), fixtureAction()); err == nil {
				t.Fatal("invalid result accepted")
			}
		})
	}
	nested := strings.Replace(string(valid), `"id": 2`, `"id": 99, "id": 2`, 1)
	if _, err := DecodeMessage(strings.NewReader(nested), fixtureAction()); err == nil {
		t.Fatal("duplicate action identity accepted")
	}
}

func TestLaunchCannotClaimCompletionWithoutHandleOrNoChild(t *testing.T) {
	a := lifecycle.Action{ID: 1, Generation: "7001-1234abcd", Node: "a", Kind: lifecycle.Launch}
	for _, outcome := range []lifecycle.Outcome{lifecycle.Failure, lifecycle.Unknown, lifecycle.Pending} {
		b, err := json.Marshal(Message{Version: 1, Result: lifecycle.Result{Action: a, Outcome: outcome}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeMessage(bytes.NewReader(b), a); err == nil {
			t.Fatal("ambiguous launch completion accepted", outcome)
		}
	}
}

func TestStructuredCleanupRequiresIndependentEvidence(t *testing.T) {
	a := lifecycle.Action{ID: 1, Generation: "7001-1234abcd", Node: "node-a", Kind: lifecycle.InspectCleanup}
	m := Message{Version: 1, Result: lifecycle.Result{Action: a, Outcome: lifecycle.Success}}
	b, e := json.Marshal(m)
	if e != nil {
		t.Fatal(e)
	}
	if _, e := DecodeMessage(bytes.NewReader(b), a); e == nil {
		t.Fatal("zero status without evidence accepted")
	}
	ack, e := ParseAcknowledgement([]byte("library noise\n7001-1234abcd 2 node-a\n"), a, 2)
	if e != nil {
		t.Fatal(e)
	}
	m.Ack = ack
	var out bytes.Buffer
	if e := EncodeMessage(&out, m); e != nil {
		t.Fatal(e)
	}
	for _, raw := range []string{"7001-1234abcd 2 node-a", "7002-ffffffff 2 node-a\n", "7001-1234abcd 3 node-a\n", "7001-1234abcd 2 other\n", "7001-1234abcd 2 node-a\n7001-1234abcd 2 node-a\n"} {
		if _, e := ParseAcknowledgement([]byte(raw), a, 2); e == nil {
			t.Fatal("invalid ack accepted", raw)
		}
	}
}
