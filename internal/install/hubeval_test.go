package install

import (
	"testing"

	"github.com/verdictlayer/nexusrun/internal/eval"
)

func TestGateDecidesActivation(t *testing.T) {
	var none *Tests
	if none.GateFailure() == "" {
		t.Fatal("no acceptance run must not activate a version")
	}
	failed := &Tests{Status: Failed, Passed: 11, Failed: 4, Gate: &eval.Verdict{Reasons: []string{"11 of 15 passed; 12 needed"}},
		Cases: []TestCase{{Name: "a", Status: "pass"}, {Name: "b", Status: "fail"}}}
	if got := failed.GateFailure(); got != "11 of 15 passed; 12 needed" {
		t.Fatalf("reason: %q", got)
	}
	ev := failed.HubEvaluation("sha256:x", "llama.cpp")
	if ev.GatePassed || ev.Total != 15 || len(ev.Failed) != 1 || ev.Failed[0] != "b" {
		t.Fatalf("evaluation: %+v", ev)
	}
	passed := &Tests{Status: Passed, Passed: 12, Failed: 3, Gate: &eval.Verdict{Passed: true}}
	if passed.GateFailure() != "" || !passed.HubEvaluation("", "").GatePassed {
		t.Fatal("a passing gate must activate")
	}
}
