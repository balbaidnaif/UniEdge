package config

import "time"

type HealthConfig struct {
	Path             string `json:"path"`
	Port             int    `json:"port"`
	IntervalSec      int    `json:"interval_sec"`
	TimeoutSec       int    `json:"timeout_sec"`
	FailureThreshold int    `json:"failure_threshold"`
}

type ScalingPolicy struct {
	MinReplicas       int `json:"min_replicas"`
	MaxReplicas       int `json:"max_replicas"`
	BurstThresholdRPS int `json:"burst_threshold_rps"`
	CooldownSeconds   int `json:"cooldown_seconds"`
}

type FunctionConfig struct {
	FunctionID    string         `json:"function_id"`
	Image         string         `json:"image"`
	MemoryMB      int            `json:"memory_mb"`
	CPUShares     int            `json:"cpu_shares"`
	Health        HealthConfig   `json:"health"`
	Scaling       ScalingPolicy  `json:"scaling"`
	RestartPolicy *RestartPolicy `json:"restart_policy,omitempty"`
}

type DeployCommand struct {
	Function FunctionConfig `json:"function"`
}

type Instance struct {
	InstanceID   string    `json:"instance_id"`
	FunctionID   string    `json:"function_id"`
	PID          int       `json:"pid"`
	HostPort     int       `json:"host_port"`
	CgroupPath   string    `json:"cgroup_path"`
	Status       string    `json:"status"`
	StartedAt    time.Time `json:"started_at"`
	RestartCount int       `json:"restart_count"`
}
