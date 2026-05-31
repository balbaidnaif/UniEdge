package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMaxAttemptsOrDefault_Zero(t *testing.T) {
	if got := (RestartPolicy{}).MaxAttemptsOrDefault(); got != DefaultMaxAttempts {
		t.Errorf("zero MaxAttempts: got %d, want %d", got, DefaultMaxAttempts)
	}
}

func TestMaxAttemptsOrDefault_Negative(t *testing.T) {
	if got := (RestartPolicy{MaxAttempts: -3}).MaxAttemptsOrDefault(); got != DefaultMaxAttempts {
		t.Errorf("negative MaxAttempts: got %d, want %d", got, DefaultMaxAttempts)
	}
}

func TestMaxAttemptsOrDefault_Custom(t *testing.T) {
	if got := (RestartPolicy{MaxAttempts: 7}).MaxAttemptsOrDefault(); got != 7 {
		t.Errorf("custom MaxAttempts: got %d, want 7", got)
	}
}

func TestBackoff_DefaultsWhenEmpty(t *testing.T) {
	got := (RestartPolicy{}).Backoff(0)
	want := time.Duration(DefaultBackoffSec[0]) * time.Second
	if got != want {
		t.Errorf("attempt 0 with empty BackoffSec: got %s, want %s", got, want)
	}
}

func TestBackoff_CustomSequence(t *testing.T) {
	p := RestartPolicy{BackoffSec: []int{2, 4, 8}}
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{0, 2 * time.Second},
		{1, 4 * time.Second},
		{2, 8 * time.Second},
	}
	for _, tc := range cases {
		if got := p.Backoff(tc.attempt); got != tc.want {
			t.Errorf("attempt %d: got %s, want %s", tc.attempt, got, tc.want)
		}
	}
}

func TestBackoff_BeyondLastIndex(t *testing.T) {
	p := RestartPolicy{BackoffSec: []int{1, 2}}
	if got := p.Backoff(5); got != 2*time.Second {
		t.Errorf("attempt past end should saturate: got %s, want 2s", got)
	}
}

func TestBackoff_NegativeAttempt(t *testing.T) {
	p := RestartPolicy{BackoffSec: []int{3, 6}}
	if got := p.Backoff(-1); got != 3*time.Second {
		t.Errorf("attempt -1: got %s, want 3s (first element)", got)
	}
}

func TestRestartPolicy_OmitemptyJSON(t *testing.T) {
	// FunctionConfig without a RestartPolicy must not emit a "restart_policy"
	// key — backward compatibility for legacy JSON consumers.
	fc := FunctionConfig{
		FunctionID: "f",
		Image:      "img",
		MemoryMB:   64,
		CPUShares:  500,
	}
	out, err := json.Marshal(fc)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(out), "restart_policy") {
		t.Errorf("expected no restart_policy key in %s", out)
	}
}

func TestRestartPolicy_RoundTrip(t *testing.T) {
	in := FunctionConfig{
		FunctionID: "f",
		Image:      "img",
		MemoryMB:   64,
		CPUShares:  500,
		RestartPolicy: &RestartPolicy{
			Enabled:     true,
			MaxAttempts: 3,
			BackoffSec:  []int{1, 2, 5},
		},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out FunctionConfig
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if out.RestartPolicy == nil {
		t.Fatal("RestartPolicy round-tripped as nil")
	}
	if !reflect.DeepEqual(in.RestartPolicy, out.RestartPolicy) {
		t.Errorf("round-trip mismatch:\nin  = %+v\nout = %+v", in.RestartPolicy, out.RestartPolicy)
	}
}
