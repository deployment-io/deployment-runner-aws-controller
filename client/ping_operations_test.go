package client

import (
	"testing"

	"github.com/deployment-io/deployment-runner-aws-controller/utils"
)

func TestPingArgsScalingReport(t *testing.T) {
	r := &RunnerClient{organizationID: "org"}
	state := &utils.ScalingStateType{}

	if args := r.pingArgs(true, state); args.ScalingReport != nil {
		t.Fatalf("expected no report before discovery, got %+v", args.ScalingReport)
	}

	state.SetStack("arn:aws:cloudformation:us-east-1:123:stack/dr/abc", true, "m6a.large")
	args := r.pingArgs(false, state)
	if args.ScalingReport == nil {
		t.Fatal("expected a report after discovery")
	}
	if args.ScalingReport.StackID != "arn:aws:cloudformation:us-east-1:123:stack/dr/abc" ||
		!args.ScalingReport.StackSupportsScaling || args.ScalingReport.StackInstanceType != "m6a.large" {
		t.Fatalf("unexpected report %+v", args.ScalingReport)
	}
}
