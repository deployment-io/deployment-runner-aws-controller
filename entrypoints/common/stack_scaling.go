package common

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	asgTypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfTypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/smithy-go"
	"github.com/deployment-io/deployment-runner-aws-controller/utils"
	"github.com/deployment-io/deployment-runner-kit/cloud_api_clients"
	"github.com/deployment-io/deployment-runner-kit/ping"
)

const (
	instanceTypeParameterKey = "InstanceType"
	stackResourceType        = "AWS::CloudFormation::Stack"
	noUpdatesMessage         = "No updates are to be performed"
	stackUpdateTimedOut      = "stack update timed out"

	StackDiscoveryInterval  = 5 * time.Minute
	stackUpdatePollInterval = 10 * time.Second
	stackUpdateTimeout      = 30 * time.Minute
	maxStackEventPages      = 5
)

// machineStartErrorCodes are the AWS refusals to start a machine that the controller reports.
var machineStartErrorCodes = []string{"InsufficientInstanceCapacity", "VcpuLimitExceeded"}

// attemptedStackUpdate is a (desired type, set time) pair the controller has already tried.
type attemptedStackUpdate struct {
	instanceType string
	setTs        int64
}

// stackUpdateDecision is everything shouldApplyStackUpdate looks at.
type stackUpdateDecision struct {
	hasInstances         bool
	stackSupportsScaling bool
	stackInstanceType    string
	stackStatus          string
	desiredInstanceType  string
	desiredSetTs         int64
	attempted            attemptedStackUpdate
}

func shouldApplyStackUpdate(d stackUpdateDecision) bool {
	if d.hasInstances || !d.stackSupportsScaling {
		return false
	}
	if len(d.desiredInstanceType) == 0 || d.desiredInstanceType == d.stackInstanceType {
		return false
	}
	if d.attempted == (attemptedStackUpdate{instanceType: d.desiredInstanceType, setTs: d.desiredSetTs}) {
		return false
	}
	return !strings.HasSuffix(d.stackStatus, "_IN_PROGRESS")
}

// stackInstanceType returns the stack's InstanceType parameter and whether it has one.
func stackInstanceType(parameters []cfTypes.Parameter) (string, bool) {
	for _, parameter := range parameters {
		if aws.ToString(parameter.ParameterKey) == instanceTypeParameterKey {
			return aws.ToString(parameter.ParameterValue), true
		}
	}
	return "", false
}

// updateStackParameters keeps every existing parameter's previous value except InstanceType.
func updateStackParameters(existing []cfTypes.Parameter, instanceType string) []cfTypes.Parameter {
	parameters := make([]cfTypes.Parameter, 0, len(existing))
	for _, parameter := range existing {
		key := aws.ToString(parameter.ParameterKey)
		if key == instanceTypeParameterKey {
			parameters = append(parameters, cfTypes.Parameter{
				ParameterKey:   aws.String(key),
				ParameterValue: aws.String(instanceType),
			})
			continue
		}
		parameters = append(parameters, cfTypes.Parameter{
			ParameterKey:     aws.String(key),
			UsePreviousValue: aws.Bool(true),
		})
	}
	return parameters
}

func isNoUpdatesError(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "ValidationError" &&
		strings.Contains(apiErr.ErrorMessage(), noUpdatesMessage)
}

// firstFailedEventReason scans events newest first down to this update's own stack-level
// UPDATE_IN_PROGRESS event and returns the reason of the earliest _FAILED event after it.
// found is false while that start event hasn't been reached yet.
func firstFailedEventReason(events []cfTypes.StackEvent, stackID string) (reason string, found bool) {
	for _, event := range events {
		if aws.ToString(event.ResourceType) == stackResourceType && aws.ToString(event.PhysicalResourceId) == stackID &&
			event.ResourceStatus == cfTypes.ResourceStatusUpdateInProgress {
			return reason, true
		}
		if strings.HasSuffix(string(event.ResourceStatus), "_FAILED") {
			reason = aws.ToString(event.ResourceStatusReason)
		}
	}
	return reason, false
}

// stackUpdateErrorText picks the reported reason for a failed update.
func stackUpdateErrorText(eventReason string, apiErr error) string {
	if len(eventReason) > 0 {
		return eventReason
	}
	if apiErr != nil {
		return apiErr.Error()
	}
	return stackUpdateTimedOut
}

type scalingActivityOutcome int

const (
	scalingActivityOther scalingActivityOutcome = iota
	scalingActivityStartFailed
	scalingActivitySucceeded
)

// classifyScalingActivity reads the latest scaling activity of the group. For a reported
// start failure it also returns the error code.
func classifyScalingActivity(activities []asgTypes.Activity) (scalingActivityOutcome, string) {
	if len(activities) == 0 {
		return scalingActivityOther, ""
	}
	latest := activities[0]
	switch latest.StatusCode {
	case asgTypes.ScalingActivityStatusCodeSuccessful:
		return scalingActivitySucceeded, ""
	case asgTypes.ScalingActivityStatusCodeFailed:
		for _, code := range machineStartErrorCodes {
			if strings.Contains(aws.ToString(latest.StatusMessage), code) {
				return scalingActivityStartFailed, code
			}
		}
	}
	return scalingActivityOther, ""
}

// StackScaler discovers the runner's CloudFormation stack and applies the machine size the
// dashboard asks for.
type StackScaler struct {
	region    string
	asgName   string
	state     *utils.ScalingStateType
	attempted attemptedStackUpdate
}

func NewStackScaler(region, osStr, cpuStr, organizationID string) *StackScaler {
	return &StackScaler{
		region:  region,
		asgName: getDeploymentRunnerAsgName(osStr, cpuStr, organizationID, region),
		state:   &utils.ScalingState,
	}
}

func (s *StackScaler) describeStack(cfClient *cloudformation.Client, stackID string) (*cfTypes.Stack, error) {
	describeStacksOutput, err := cfClient.DescribeStacks(context.TODO(), &cloudformation.DescribeStacksInput{
		StackName: aws.String(stackID),
	})
	if err != nil {
		return nil, err
	}
	if len(describeStacksOutput.Stacks) != 1 {
		return nil, fmt.Errorf("stack %s not found", stackID)
	}
	return &describeStacksOutput.Stacks[0], nil
}

// Discover finds the stack from the Auto Scaling group and stores it in the report.
// On an error the previous report is kept.
func (s *StackScaler) Discover() {
	cfClient, err := cloud_api_clients.GetCloudFormationClient(s.region)
	if err != nil {
		log.Printf("stack discovery: %s", err)
		return
	}
	describeStackResourcesOutput, err := cfClient.DescribeStackResources(context.TODO(), &cloudformation.DescribeStackResourcesInput{
		PhysicalResourceId: aws.String(s.asgName),
	})
	if err != nil {
		log.Printf("stack discovery: %s", err)
		return
	}
	if len(describeStackResourcesOutput.StackResources) == 0 {
		log.Printf("stack discovery: no stack owns %s", s.asgName)
		return
	}
	stackID := aws.ToString(describeStackResourcesOutput.StackResources[0].StackId)
	stack, err := s.describeStack(cfClient, stackID)
	if err != nil {
		log.Printf("stack discovery: %s", err)
		return
	}
	instanceType, supportsScaling := stackInstanceType(stack.Parameters)
	s.state.SetStack(stackID, supportsScaling, instanceType)
}

// MaybeApply updates the stack to the desired machine size when the group has no instances.
// It blocks until the update ends, so the main loop doesn't scale up meanwhile, and returns
// whether it updated the stack.
func (s *StackScaler) MaybeApply(hasInstances bool) bool {
	report := s.state.Report()
	if report == nil {
		return false
	}
	desiredInstanceType, desiredSetTs := s.state.GetDesired()
	decision := stackUpdateDecision{
		hasInstances:         hasInstances,
		stackSupportsScaling: report.StackSupportsScaling,
		stackInstanceType:    report.StackInstanceType,
		desiredInstanceType:  desiredInstanceType,
		desiredSetTs:         desiredSetTs,
		attempted:            s.attempted,
	}
	if !shouldApplyStackUpdate(decision) {
		return false
	}

	cfClient, err := cloud_api_clients.GetCloudFormationClient(s.region)
	if err != nil {
		log.Printf("stack update: %s", err)
		return false
	}
	stack, err := s.describeStack(cfClient, report.StackID)
	if err != nil {
		log.Printf("stack update: %s", err)
		return false
	}
	decision.stackInstanceType, decision.stackSupportsScaling = stackInstanceType(stack.Parameters)
	decision.stackStatus = string(stack.StackStatus)
	if !shouldApplyStackUpdate(decision) {
		return false
	}

	s.apply(cfClient, stack, desiredInstanceType, desiredSetTs)
	s.Discover()
	return true
}

func (s *StackScaler) apply(cfClient *cloudformation.Client, stack *cfTypes.Stack, instanceType string, setTs int64) {
	stackID := aws.ToString(stack.StackId)
	s.attempted = attemptedStackUpdate{instanceType: instanceType, setTs: setTs}
	s.state.UpdateReport(func(report *ping.ScalingReportV1) {
		report.StackUpdateFailedInstanceType = ""
		report.StackUpdateError = ""
	})
	log.Printf("updating stack %s to instance type %s", stackID, instanceType)

	_, err := cfClient.UpdateStack(context.TODO(), &cloudformation.UpdateStackInput{
		StackName:           aws.String(stackID),
		UsePreviousTemplate: aws.Bool(true),
		Capabilities:        []cfTypes.Capability{cfTypes.CapabilityCapabilityNamedIam},
		Parameters:          updateStackParameters(stack.Parameters, instanceType),
	})
	if err != nil {
		if isNoUpdatesError(err) {
			return
		}
		s.reportStackUpdateFailure(instanceType, stackUpdateErrorText("", err))
		return
	}

	deadline := time.Now().Add(stackUpdateTimeout)
	for time.Now().Before(deadline) {
		time.Sleep(stackUpdatePollInterval)
		current, err := s.describeStack(cfClient, stackID)
		if err != nil {
			log.Printf("stack update: %s", err)
			continue
		}
		switch current.StackStatus {
		case cfTypes.StackStatusUpdateComplete:
			log.Printf("stack %s updated to instance type %s", stackID, instanceType)
			return
		case cfTypes.StackStatusUpdateRollbackComplete, cfTypes.StackStatusUpdateRollbackFailed, cfTypes.StackStatusUpdateFailed:
			reason := s.updateFailureReason(cfClient, stackID)
			if len(reason) == 0 {
				reason = fmt.Sprintf("stack update ended in %s", current.StackStatus)
			}
			s.reportStackUpdateFailure(instanceType, reason)
			return
		}
	}
	s.reportStackUpdateFailure(instanceType, stackUpdateErrorText(s.updateFailureReason(cfClient, stackID), nil))
}

func (s *StackScaler) reportStackUpdateFailure(instanceType, reason string) {
	log.Printf("stack update to instance type %s failed: %s", instanceType, reason)
	s.state.UpdateReport(func(report *ping.ScalingReportV1) {
		report.StackUpdateFailedInstanceType = instanceType
		report.StackUpdateError = reason
	})
}

// updateFailureReason reads the stack events back to this update's start.
func (s *StackScaler) updateFailureReason(cfClient *cloudformation.Client, stackID string) string {
	var events []cfTypes.StackEvent
	var nextToken *string
	for page := 0; page < maxStackEventPages; page++ {
		describeStackEventsOutput, err := cfClient.DescribeStackEvents(context.TODO(), &cloudformation.DescribeStackEventsInput{
			StackName: aws.String(stackID),
			NextToken: nextToken,
		})
		if err != nil {
			log.Printf("stack update: %s", err)
			break
		}
		events = append(events, describeStackEventsOutput.StackEvents...)
		if _, found := firstFailedEventReason(events, stackID); found || describeStackEventsOutput.NextToken == nil {
			break
		}
		nextToken = describeStackEventsOutput.NextToken
	}
	reason, _ := firstFailedEventReason(events, stackID)
	return reason
}

// CheckMachineStart reports AWS refusals to start the machine, and clears them after a start succeeds.
func (s *StackScaler) CheckMachineStart() {
	asgClient, err := cloud_api_clients.GetAsgClient(s.region)
	if err != nil {
		log.Printf("scaling activities: %s", err)
		return
	}
	describeScalingActivitiesOutput, err := asgClient.DescribeScalingActivities(context.TODO(), &autoscaling.DescribeScalingActivitiesInput{
		AutoScalingGroupName: aws.String(s.asgName),
		MaxRecords:           aws.Int32(1),
	})
	if err != nil {
		log.Printf("scaling activities: %s", err)
		return
	}
	outcome, code := classifyScalingActivity(describeScalingActivitiesOutput.Activities)
	switch outcome {
	case scalingActivityStartFailed:
		message := aws.ToString(describeScalingActivitiesOutput.Activities[0].StatusMessage)
		s.state.UpdateReport(func(report *ping.ScalingReportV1) {
			report.MachineStartErrorCode = code
			report.MachineStartError = message
			report.MachineStartFailedInstanceType = report.StackInstanceType
		})
	case scalingActivitySucceeded:
		s.state.UpdateReport(func(report *ping.ScalingReportV1) {
			report.MachineStartErrorCode = ""
			report.MachineStartError = ""
			report.MachineStartFailedInstanceType = ""
		})
	}
}

// GetDeploymentRunnerAsgState returns whether the group's desired capacity is above 0 and
// whether it has any instances.
func GetDeploymentRunnerAsgState(region, osStr, cpuStr, organizationID string) (live, hasInstances bool, err error) {
	asgClient, err := cloud_api_clients.GetAsgClient(region)
	if err != nil {
		return false, false, err
	}
	describeAutoScalingGroupsOutput, err := asgClient.DescribeAutoScalingGroups(context.TODO(), &autoscaling.DescribeAutoScalingGroupsInput{
		AutoScalingGroupNames: []string{getDeploymentRunnerAsgName(osStr, cpuStr, organizationID, region)},
	})
	if err != nil {
		return false, false, err
	}
	if describeAutoScalingGroupsOutput == nil || len(describeAutoScalingGroupsOutput.AutoScalingGroups) != 1 {
		return false, false, nil
	}
	group := describeAutoScalingGroupsOutput.AutoScalingGroups[0]
	return aws.ToInt32(group.DesiredCapacity) > 0, len(group.Instances) > 0, nil
}
