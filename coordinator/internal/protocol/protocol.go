// Package protocol defines the versioned coordinator/adapter wire contract.
// Decoding is strict; it never executes a command or inspects the filesystem.
package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"path/filepath"
	"strings"
	"time"

	"coordinator/internal/lifecycle"
)

const Version = 1
const MaxMessageBytes = 1 << 20

type Config struct {
	Version                    int      `json:"version"`
	Generation                 string   `json:"generation"`
	Nodes                      []string `json:"nodes"`
	Launcher                   string   `json:"launcher"`
	ScriptPath                 string   `json:"script_path"`
	StateDir                   string   `json:"state_dir"`
	ScratchDir                 string   `json:"scratch_dir"`
	Concurrency                int      `json:"startup_concurrency"`
	ProbeRoutes                bool     `json:"probe_routes"`
	FullPreflight              bool     `json:"full_preflight"`
	OperationTimeoutSeconds    int      `json:"operation_timeout_seconds"`
	ImagePrepareTimeoutSeconds int      `json:"image_prepare_timeout_seconds,omitempty"`
	BootstrapTimeoutSeconds    int      `json:"bootstrap_timeout_seconds"`
	CleanupTimeoutSeconds      int      `json:"cleanup_timeout_seconds"`
	PollIntervalMilliseconds   int      `json:"poll_interval_milliseconds"`
}

func (c Config) Lifecycle() lifecycle.Config {
	return lifecycle.Config{
		Generation:          c.Generation,
		Nodes:               append([]string(nil), c.Nodes...),
		Concurrency:         c.Concurrency,
		ProbeRoutes:         c.ProbeRoutes,
		FullPreflight:       c.FullPreflight,
		OperationTimeout:    time.Duration(c.OperationTimeoutSeconds) * time.Second,
		ImagePrepareTimeout: time.Duration(c.ImagePrepareTimeoutSeconds) * time.Second,
		BootstrapTimeout:    time.Duration(c.BootstrapTimeoutSeconds) * time.Second,
		CleanupTimeout:      time.Duration(c.CleanupTimeoutSeconds) * time.Second,
		PollInterval:        time.Duration(c.PollIntervalMilliseconds) * time.Millisecond,
	}
}
func (c Config) Validate() error {
	if c.Version != Version {
		return fmt.Errorf("unsupported configuration version")
	}
	switch c.Launcher {
	case "local", "ssh", "slurm":
	default:
		return fmt.Errorf("unsupported launcher")
	}
	if c.Launcher == "local" && len(c.Nodes) != 1 {
		return fmt.Errorf("local launcher requires one node")
	}
	for _, p := range []string{c.ScriptPath, c.StateDir, c.ScratchDir} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" || strings.ContainsAny(p, "\x00\r\n") {
			return fmt.Errorf("paths must be absolute, clean, non-root paths")
		}
	}
	for _, n := range c.Nodes {
		if strings.HasPrefix(n, "-") || strings.ContainsAny(n, "\x00\t\r\n /\\") {
			return fmt.Errorf("invalid node name")
		}
	}
	// Check integers BEFORE duration conversion, so hostile wire values cannot wrap.
	if c.ImagePrepareTimeoutSeconds < 0 || c.ImagePrepareTimeoutSeconds > 86400 {
		return fmt.Errorf("image preparation timeout seconds must be 0–86400")
	}
	for _, seconds := range []int{c.OperationTimeoutSeconds, c.BootstrapTimeoutSeconds, c.CleanupTimeoutSeconds} {
		if seconds < 1 || seconds > 86400 {
			return fmt.Errorf("timeout seconds must be 1–86400")
		}
	}
	if c.BootstrapTimeoutSeconds > 9999 {
		return fmt.Errorf("bootstrap timeout must be 1–9999 seconds")
	}
	if c.PollIntervalMilliseconds < 1 || c.PollIntervalMilliseconds > 86400000 {
		return fmt.Errorf("poll interval out of range")
	}
	return c.Lifecycle().Validate()
}

// Message results echo the entire reserved action. A private, structured payload
// carries data for later resolution by the runner; human logs are separate.
// Launch success means the LOCAL child is owned. It is not remote readiness.
type Message struct {
	Version int              `json:"version"`
	Result  lifecycle.Result `json:"result"`
	Payload *Probe           `json:"probe,omitempty"`
	Ack     *Acknowledgement `json:"ack,omitempty"`
}
type Probe struct {
	IP        string `json:"ip,omitempty"`
	Device    string `json:"device"`
	MTU       int    `json:"mtu"`
	OnLink    bool   `json:"on_link"`
	SpeedMbps int64  `json:"speed_mbps,omitempty"`
}

func DecodeConfig(r io.Reader) (Config, error) {
	var c Config
	if err := decode(r, &c); err != nil {
		return Config{}, err
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}
func DecodeMessage(r io.Reader, expected lifecycle.Action) (Message, error) {
	var m Message
	if err := decode(r, &m); err != nil {
		return Message{}, err
	}
	if m.Version != Version {
		return Message{}, fmt.Errorf("unsupported result version")
	}
	if m.Result.Action != expected {
		return Message{}, fmt.Errorf("result identity does not match reserved operation")
	}
	if err := m.Result.Validate(); err != nil {
		return Message{}, err
	}
	if m.Payload != nil {
		if expected.Kind != lifecycle.ProbeRoute && expected.Kind != lifecycle.DiscoverController {
			return Message{}, fmt.Errorf("probe payload on non-probe operation")
		}
		if expected.Kind == lifecycle.DiscoverController && m.Result.Outcome == lifecycle.Success {
			ip, err := netip.ParseAddr(m.Payload.IP)
			if err != nil || !ip.Is4() {
				return Message{}, fmt.Errorf("controller probe requires an IPv4 address")
			}
		}
		if m.Payload.Device == "" || strings.ContainsAny(m.Payload.Device, "\x00\t\r\n ") || m.Payload.MTU < 576 || m.Payload.MTU > 65520 || m.Payload.SpeedMbps < 0 {
			return Message{}, fmt.Errorf("invalid probe payload")
		}
	}
	if m.Result.Outcome == lifecycle.Success && (expected.Kind == lifecycle.ProbeRoute || expected.Kind == lifecycle.DiscoverController) && m.Payload == nil {
		return Message{}, fmt.Errorf("missing successful probe payload")
	}
	if m.Ack != nil {
		if expected.Kind != lifecycle.InspectCleanup && expected.Kind != lifecycle.Sweep {
			return Message{}, fmt.Errorf("ack on non-cleanup operation")
		}
		if m.Ack.Generation != expected.Generation || m.Ack.Node != expected.Node || m.Ack.Bubble < 1 {
			return Message{}, fmt.Errorf("acknowledgement identity mismatch")
		}
	}
	if m.Result.Outcome == lifecycle.Success && (expected.Kind == lifecycle.InspectCleanup || expected.Kind == lifecycle.Sweep) && m.Ack == nil {
		return Message{}, fmt.Errorf("cleanup success requires acknowledgement evidence")
	}
	return m, nil
}
func decode(r io.Reader, dst any) error {
	b, err := io.ReadAll(io.LimitReader(r, MaxMessageBytes+1))
	if err != nil {
		return fmt.Errorf("read protocol message: %w", err)
	}
	if len(b) > MaxMessageBytes {
		return fmt.Errorf("protocol message too large")
	}
	// encoding/json accepts duplicate keys. Reject them explicitly, including in
	// nested action identities, instead of letting the final occurrence win.
	scan := json.NewDecoder(bytes.NewReader(b))
	if err := uniqueKeys(scan, 0); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return fmt.Errorf("invalid protocol JSON: %w", err)
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("protocol message must contain exactly one JSON value")
	}
	return nil
}
func uniqueKeys(d *json.Decoder, depth int) error {
	if depth > 32 {
		return fmt.Errorf("protocol JSON nesting exceeds 32 levels")
	}
	t, err := d.Token()
	if err != nil {
		return fmt.Errorf("invalid JSON token: %w", err)
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for d.More() {
			t, err = d.Token()
			if err != nil {
				return err
			}
			key, ok := t.(string)
			key = strings.ToLower(key)
			if !ok || seen[key] {
				return fmt.Errorf("duplicate or invalid JSON key")
			}
			seen[key] = true
			if err := uniqueKeys(d, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := uniqueKeys(d, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unexpected JSON delimiter")
	}
	_, err = d.Token()
	return err
}
