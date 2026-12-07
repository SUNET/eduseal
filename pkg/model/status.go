package model

import (
	"fmt"
	"sync/atomic"
	"time"
)

const (
	// StatusOK is the status format of a healthy service.
	StatusOK = "STATUS_OK_%s"

	// StatusFail is the status format of an unhealthy service.
	StatusFail = "STATUS_FAIL_%s"
)

// Build variables, set with -ldflags -X at build time.
var (
	BuildVariableGitCommit = "undef"
	BuildVariableTimestamp = "undef"
	BuildVariableGoVersion = "undef"
	BuildVariableGoArch    = "undef"
	BuildVariableGitBranch = "undef"
	BuildVersion           = "undef"
	ServiceName            = "undef"
)

// Probe is the result of one dependency check.
type Probe struct {
	Name          string    `json:"name,omitempty"`
	Healthy       bool      `json:"healthy,omitempty"`
	Message       string    `json:"message,omitempty"`
	LastCheckedTS time.Time `json:"lastCheckedTS"`
}

// ProbeStore holds the latest probe result. It is safe for concurrent use.
type ProbeStore struct {
	previous atomic.Pointer[Probe]
}

// Store replaces the latest probe result.
func (s *ProbeStore) Store(probe *Probe) {
	s.previous.Store(probe)
}

// Load returns the latest probe result, or nil if no probe has run yet.
func (s *ProbeStore) Load() *Probe {
	return s.previous.Load()
}

// Probes is a list of probe results.
type Probes []*Probe

// BuildVariables describes the running binary.
type BuildVariables struct {
	GitCommit   string `json:"git_commit,omitempty"`
	GitBranch   string `json:"git_branch,omitempty"`
	Timestamp   string `json:"timestamp,omitempty"`
	GoVersion   string `json:"go_version,omitempty"`
	GoArch      string `json:"go_arch,omitempty"`
	Version     string `json:"version,omitempty"`
	ServiceName string `json:"service_name,omitempty"`
}

// StatusData is the body of a status reply.
type StatusData struct {
	ServiceName    string          `json:"serviceName,omitempty"`
	BuildVariables *BuildVariables `json:"build_variables,omitempty"`
	Probes         []*Probe        `json:"probes,omitempty"`
	Status         string          `json:"status,omitempty"`
}

// StatusReply is the reply of the health endpoint.
type StatusReply struct {
	Data *StatusData `json:"data,omitempty"`
}

// Check reports the service as failed if any probe is missing or unhealthy.
func (probes Probes) Check(serviceName string) *StatusReply {
	reply := &StatusReply{
		Data: &StatusData{
			ServiceName: serviceName,
			BuildVariables: &BuildVariables{
				GitCommit:   BuildVariableGitCommit,
				GitBranch:   BuildVariableGitBranch,
				Timestamp:   BuildVariableTimestamp,
				GoVersion:   BuildVariableGoVersion,
				GoArch:      BuildVariableGoArch,
				Version:     BuildVersion,
				ServiceName: ServiceName,
			},
			Probes: []*Probe{},
			Status: fmt.Sprintf(StatusOK, serviceName),
		},
	}

	for _, probe := range probes {
		if probe == nil || !probe.Healthy {
			reply.Data.Status = fmt.Sprintf(StatusFail, serviceName)
		}

		if probe != nil {
			reply.Data.Probes = append(reply.Data.Probes, probe)
		}
	}

	return reply
}
