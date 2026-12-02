package utils

import (
	"sync"

	"github.com/deployment-io/deployment-runner-kit/ping"
)

// ScalingStateType holds the machine size the dashboard asked for (from the last ping reply)
// and the stack report the controller sends on every ping.
type ScalingStateType struct {
	sync.Mutex
	desiredInstanceType      string
	desiredInstanceTypeSetTs int64
	report                   *ping.ScalingReportV1
}

func (s *ScalingStateType) SetDesired(desiredInstanceType string, desiredInstanceTypeSetTs int64) {
	s.Lock()
	defer s.Unlock()
	s.desiredInstanceType = desiredInstanceType
	s.desiredInstanceTypeSetTs = desiredInstanceTypeSetTs
}

func (s *ScalingStateType) GetDesired() (desiredInstanceType string, desiredInstanceTypeSetTs int64) {
	s.Lock()
	defer s.Unlock()
	return s.desiredInstanceType, s.desiredInstanceTypeSetTs
}

// Report returns a copy of the current report, or nil until the stack is first discovered.
func (s *ScalingStateType) Report() *ping.ScalingReportV1 {
	s.Lock()
	defer s.Unlock()
	if s.report == nil {
		return nil
	}
	report := *s.report
	return &report
}

// SetStack records a successful stack discovery, keeping the failure fields.
func (s *ScalingStateType) SetStack(stackID string, stackSupportsScaling bool, stackInstanceType string) {
	s.Lock()
	defer s.Unlock()
	if s.report == nil {
		s.report = &ping.ScalingReportV1{}
	}
	s.report.StackID = stackID
	s.report.StackSupportsScaling = stackSupportsScaling
	s.report.StackInstanceType = stackInstanceType
}

// UpdateReport applies update to the report. It does nothing before the stack is discovered.
func (s *ScalingStateType) UpdateReport(update func(report *ping.ScalingReportV1)) {
	s.Lock()
	defer s.Unlock()
	if s.report == nil {
		return
	}
	update(s.report)
}

var ScalingState = ScalingStateType{}
