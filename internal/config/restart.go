package config

import "time"

// RestartPolicy controls whether and how the daemon's healer redeploys an
// instance after the monitor detects a crash. Zero value is opt-out: a
// FunctionConfig with no restart_policy field unmarshals to RestartPolicy{}
// (Enabled=false), and the healer ignores it.
type RestartPolicy struct {
	Enabled     bool  `json:"enabled"`
	MaxAttempts int   `json:"max_attempts,omitempty"`
	BackoffSec  []int `json:"backoff_sec,omitempty"`
}

// DefaultMaxAttempts caps the number of consecutive redeploy attempts the
// healer will make for a single function before giving up.
const DefaultMaxAttempts = 5

// DefaultBackoffSec is the per-attempt wait sequence the healer uses when
// RestartPolicy.BackoffSec is empty. The last element is reused for any
// attempt index past the end of the slice.
var DefaultBackoffSec = []int{1, 2, 5, 10, 30}

// MaxAttemptsOrDefault returns p.MaxAttempts when positive, else DefaultMaxAttempts.
func (p RestartPolicy) MaxAttemptsOrDefault() int {
	if p.MaxAttempts <= 0 {
		return DefaultMaxAttempts
	}
	return p.MaxAttempts
}

// Backoff returns the wait duration before the (attempt+1)-th redeploy.
// Indexing is clamped: negative attempts use the first element; attempts past
// the end of the sequence reuse the last element. Empty BackoffSec falls
// back to DefaultBackoffSec.
func (p RestartPolicy) Backoff(attempt int) time.Duration {
	seq := p.BackoffSec
	if len(seq) == 0 {
		seq = DefaultBackoffSec
	}
	if attempt < 0 {
		attempt = 0
	}
	if attempt >= len(seq) {
		attempt = len(seq) - 1
	}
	return time.Duration(seq[attempt]) * time.Second
}
