package common

import (
	"errors"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	asgTypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	cfTypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"
)

const testStackID = "arn:aws:cloudformation:us-east-1:123:stack/dr/abc"

func TestShouldApplyStackUpdate(t *testing.T) {
	base := stackUpdateDecision{
		stackSupportsScaling: true,
		stackInstanceType:    "m6a.large",
		stackStatus:          "UPDATE_COMPLETE",
		desiredInstanceType:  "m6a.xlarge",
		desiredSetTs:         100,
	}
	tests := []struct {
		name   string
		modify func(d *stackUpdateDecision)
		want   bool
	}{
		{"applies", func(d *stackUpdateDecision) {}, true},
		{"instances present", func(d *stackUpdateDecision) { d.hasInstances = true }, false},
		{"unsupported stack", func(d *stackUpdateDecision) { d.stackSupportsScaling = false }, false},
		{"empty desired", func(d *stackUpdateDecision) { d.desiredInstanceType = "" }, false},
		{"desired equals stack", func(d *stackUpdateDecision) { d.desiredInstanceType = "m6a.large" }, false},
		{"already attempted", func(d *stackUpdateDecision) {
			d.attempted = attemptedStackUpdate{instanceType: "m6a.xlarge", setTs: 100}
		}, false},
		{"new set time retries", func(d *stackUpdateDecision) {
			d.attempted = attemptedStackUpdate{instanceType: "m6a.xlarge", setTs: 90}
		}, true},
		{"stack in progress", func(d *stackUpdateDecision) { d.stackStatus = "UPDATE_IN_PROGRESS" }, false},
		{"stack rollback in progress", func(d *stackUpdateDecision) { d.stackStatus = "UPDATE_ROLLBACK_IN_PROGRESS" }, false},
		{"after failed update", func(d *stackUpdateDecision) { d.stackStatus = "UPDATE_ROLLBACK_COMPLETE" }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := base
			tt.modify(&d)
			if got := shouldApplyStackUpdate(d); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUpdateStackParameters(t *testing.T) {
	existing := []cfTypes.Parameter{
		{ParameterKey: aws.String("AmiId"), ParameterValue: aws.String("/aws/service/ecs/...")},
		{ParameterKey: aws.String("InstanceType"), ParameterValue: aws.String("m6a.large")},
		{ParameterKey: aws.String("Token"), ParameterValue: aws.String("****")},
	}
	want := []cfTypes.Parameter{
		{ParameterKey: aws.String("AmiId"), UsePreviousValue: aws.Bool(true)},
		{ParameterKey: aws.String("InstanceType"), ParameterValue: aws.String("m6a.xlarge")},
		{ParameterKey: aws.String("Token"), UsePreviousValue: aws.Bool(true)},
	}
	if got := updateStackParameters(existing, "m6a.xlarge"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got, ok := stackInstanceType(existing); !ok || got != "m6a.large" {
		t.Fatalf("got %q %v", got, ok)
	}
	if _, ok := stackInstanceType(existing[2:]); ok {
		t.Fatal("expected no InstanceType parameter")
	}
}

func event(resourceType, physicalID string, status cfTypes.ResourceStatus, reason string) cfTypes.StackEvent {
	return cfTypes.StackEvent{
		ResourceType:         aws.String(resourceType),
		PhysicalResourceId:   aws.String(physicalID),
		ResourceStatus:       status,
		ResourceStatusReason: aws.String(reason),
	}
}

func TestFirstFailedEventReason(t *testing.T) {
	// newest first
	events := []cfTypes.StackEvent{
		event(stackResourceType, testStackID, cfTypes.ResourceStatusUpdateRollbackComplete, ""),
		event("AWS::AutoScaling::AutoScalingGroup", "dr-asg", cfTypes.ResourceStatusUpdateFailed, "Resource update cancelled"),
		event(stackResourceType, testStackID, cfTypes.ResourceStatusUpdateRollbackInProgress, "The following resource(s) failed to update"),
		event("AWS::EC2::LaunchTemplate", "lt-1", cfTypes.ResourceStatusUpdateFailed, "Invalid instance type"),
		event("AWS::EC2::LaunchTemplate", "lt-1", cfTypes.ResourceStatusUpdateInProgress, ""),
		event(stackResourceType, testStackID, cfTypes.ResourceStatusUpdateInProgress, "User Initiated"),
		event("AWS::EC2::LaunchTemplate", "lt-1", cfTypes.ResourceStatusUpdateFailed, "an older failure"),
		event(stackResourceType, testStackID, cfTypes.ResourceStatusUpdateInProgress, "User Initiated"),
	}
	reason, found := firstFailedEventReason(events, testStackID)
	if !found || reason != "Invalid instance type" {
		t.Fatalf("got %q %v", reason, found)
	}

	reason, found = firstFailedEventReason(events[:3], testStackID)
	if found || reason != "Resource update cancelled" {
		t.Fatalf("got %q %v", reason, found)
	}

	if got := stackUpdateErrorText("", nil); got != stackUpdateTimedOut {
		t.Fatalf("got %q", got)
	}
	if got := stackUpdateErrorText("", errors.New("api error")); got != "api error" {
		t.Fatalf("got %q", got)
	}
	if got := stackUpdateErrorText("event reason", errors.New("api error")); got != "event reason" {
		t.Fatalf("got %q", got)
	}
}

func TestIsNoUpdatesError(t *testing.T) {
	noUpdates := &smithy.GenericAPIError{Code: "ValidationError", Message: "No updates are to be performed."}
	if !isNoUpdatesError(noUpdates) {
		t.Fatal("expected no-updates error to be success")
	}
	other := &smithy.GenericAPIError{Code: "ValidationError", Message: "Parameter AmiId does not exist"}
	if isNoUpdatesError(other) || isNoUpdatesError(errors.New(noUpdatesMessage)) || isNoUpdatesError(nil) {
		t.Fatal("expected other errors to be failures")
	}
}

func activity(status asgTypes.ScalingActivityStatusCode, message string) []asgTypes.Activity {
	return []asgTypes.Activity{{StatusCode: status, StatusMessage: aws.String(message)}}
}

func TestClassifyScalingActivity(t *testing.T) {
	tests := []struct {
		name       string
		activities []asgTypes.Activity
		want       scalingActivityOutcome
		wantCode   string
	}{
		{"insufficient capacity", activity(asgTypes.ScalingActivityStatusCodeFailed,
			"We currently do not have sufficient m6a.xlarge capacity. Launching EC2 instance failed. InsufficientInstanceCapacity"),
			scalingActivityStartFailed, "InsufficientInstanceCapacity"},
		{"vcpu limit", activity(asgTypes.ScalingActivityStatusCodeFailed,
			"You have requested more vCPU capacity than your current vCPU limit. Launching EC2 instance failed. VcpuLimitExceeded"),
			scalingActivityStartFailed, "VcpuLimitExceeded"},
		{"successful", activity(asgTypes.ScalingActivityStatusCodeSuccessful, ""), scalingActivitySucceeded, ""},
		{"other failure", activity(asgTypes.ScalingActivityStatusCodeFailed, "Invalid IAM instance profile"), scalingActivityOther, ""},
		{"in progress", activity(asgTypes.ScalingActivityStatusCodeInProgress, ""), scalingActivityOther, ""},
		{"none", nil, scalingActivityOther, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, code := classifyScalingActivity(tt.activities)
			if got != tt.want || code != tt.wantCode {
				t.Fatalf("got %v %q, want %v %q", got, code, tt.want, tt.wantCode)
			}
		})
	}
}
