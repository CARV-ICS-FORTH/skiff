package protocol

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"coordinator/internal/lifecycle"
)

type ActionRequest struct {
	Version int              `json:"version"`
	Action  lifecycle.Action `json:"action"`
}

var genRE = regexp.MustCompile(`^[0-9]+-[0-9a-f]{8}$`)

func DecodeAction(r io.Reader) (lifecycle.Action, error) {
	var req ActionRequest
	if e := decode(r, &req); e != nil {
		return lifecycle.Action{}, e
	}
	a := req.Action
	if req.Version != Version || a.ID == 0 || !genRE.MatchString(a.Generation) || a.Deadline < 0 {
		return lifecycle.Action{}, fmt.Errorf("invalid action envelope")
	}
	switch a.Kind {
	case lifecycle.DiscoverController, lifecycle.ProbeRoute, lifecycle.CheckNode, lifecycle.Launch, lifecycle.Wait, lifecycle.StopNode, lifecycle.InspectCleanup, lifecycle.Sweep:
		if a.Node == "" || strings.ContainsAny(a.Node, "\x00\t\r\n /\\") || strings.HasPrefix(a.Node, "-") {
			return lifecycle.Action{}, fmt.Errorf("invalid action node")
		}
	case lifecycle.ValidateRequest, lifecycle.ResolveNetwork, lifecycle.AcquireOwnership, lifecycle.PrepareImages, lifecycle.PollCredentials, lifecycle.PublishAlias, lifecycle.RemoveGeneration, lifecycle.ReleaseOwnership, lifecycle.CancelOperation:
	default:
		return lifecycle.Action{}, fmt.Errorf("unknown action kind")
	}
	return a, nil
}
func EncodeMessage(w io.Writer, m Message) error {
	b, e := json.Marshal(m)
	if e != nil {
		return e
	}
	if _, e := DecodeMessage(strings.NewReader(string(b)), m.Result.Action); e != nil {
		return e
	}
	_, e = w.Write(append(b, '\n'))
	return e
}

var controllerLine = regexp.MustCompile(`^ip=([^ ]+) dev=([^ ]+) mtu=([0-9]+) speed=([0-9]+)$`)
var routeLine = regexp.MustCompile(`^dev=([^ ]+) mtu=([0-9]+) onlink=(yes|no)$`)

// ParseProbe accepts exactly one production machine record among launcher noise.
// It does not infer success from a human log or silently choose a duplicate.
func ParseProbe(raw []byte, kind lifecycle.Kind) (*Probe, error) {
	if len(raw) > MaxMessageBytes {
		return nil, fmt.Errorf("probe output exceeds limit")
	}
	var result *Probe
	for _, line := range strings.Split(string(raw), "\n") {
		var p Probe
		var match []string
		if kind == lifecycle.DiscoverController {
			match = controllerLine.FindStringSubmatch(line)
			if match == nil {
				continue
			}
			p.IP = match[1]
			p.Device = match[2]
			var e error
			p.MTU, e = strconv.Atoi(match[3])
			if e != nil {
				return nil, e
			}
			p.SpeedMbps, e = strconv.ParseInt(match[4], 10, 64)
			if e != nil {
				return nil, e
			}
			p.OnLink = true
		} else if kind == lifecycle.ProbeRoute {
			match = routeLine.FindStringSubmatch(line)
			if match == nil {
				continue
			}
			p.Device = match[1]
			var e error
			p.MTU, e = strconv.Atoi(match[2])
			if e != nil {
				return nil, e
			}
			p.OnLink = match[3] == "yes"
		} else {
			return nil, fmt.Errorf("not a probe operation")
		}
		if result != nil {
			return nil, fmt.Errorf("duplicate probe records")
		}
		result = &p
	}
	if result == nil {
		return nil, fmt.Errorf("missing probe record")
	}
	return result, nil
}

// Acknowledgement is the independently checked wire record produced by a bubble.
type Acknowledgement struct {
	Generation string `json:"generation"`
	Bubble     int    `json:"bubble"`
	Node       string `json:"node"`
}

func ParseAcknowledgement(raw []byte, a lifecycle.Action, bubble int) (*Acknowledgement, error) {
	if len(raw) > MaxMessageBytes {
		return nil, fmt.Errorf("acknowledgement output exceeds limit")
	}
	var ack *Acknowledgement
	for _, line := range strings.SplitAfter(string(raw), "\n") {
		if !strings.HasSuffix(line, "\n") {
			continue
		}
		fields := strings.FieldsFunc(strings.TrimSuffix(line, "\n"), func(r rune) bool { return r == ' ' || r == '\t' })
		if len(fields) == 0 || !genRE.MatchString(fields[0]) {
			continue
		}
		if len(fields) != 3 || fields[0] != a.Generation || fields[1] != strconv.Itoa(bubble) || fields[2] != a.Node {
			return nil, fmt.Errorf("acknowledgement identity mismatch")
		}
		if ack != nil {
			return nil, fmt.Errorf("duplicate acknowledgement")
		}
		ack = &Acknowledgement{Generation: fields[0], Bubble: bubble, Node: fields[2]}
	}
	if ack == nil {
		return nil, fmt.Errorf("missing acknowledgement")
	}
	return ack, nil
}
