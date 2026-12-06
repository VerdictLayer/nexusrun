package install

import (
	"strings"
	"time"

	"github.com/verdictlayer/nexusrun/internal/hub"
)

// HubEvaluation is this acceptance run as a Hub app keeps it with the
// installed version: Studio and `nexus hub install` record the same thing.
func (t *Tests) HubEvaluation(modelDigest, runtime string) *hub.LocalEvaluation {
	ev := &hub.LocalEvaluation{
		Record: t.Record, Suite: t.Suite, Passed: t.Passed, Total: t.Passed + t.Failed,
		Backend: t.Backend, Device: t.Device, Runtime: runtime, ModelDigest: modelDigest, RanAt: time.Now().UTC(),
	}
	if t.Gate != nil {
		ev.GatePassed, ev.MinPassed, ev.Required, ev.Reasons = t.Gate.Passed, t.Gate.MinPassed, t.Gate.Required, t.Gate.Reasons
	}
	for _, c := range t.Cases {
		if c.Status != "pass" {
			ev.Failed = append(ev.Failed, c.Name)
		}
	}
	return ev
}

// GateFailure says why an acceptance run did not let a version become
// active, or "" when it did.
func (t *Tests) GateFailure() string {
	if t != nil && t.Status == Passed {
		return ""
	}
	if t != nil && t.Gate != nil && len(t.Gate.Reasons) > 0 {
		return strings.Join(t.Gate.Reasons, "; ")
	}
	if t != nil && len(t.Cases) > 0 && t.Cases[0].Detail != "" {
		return t.Cases[0].Detail
	}
	return "the acceptance tests did not run"
}
