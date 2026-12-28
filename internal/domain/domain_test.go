package domain

import "testing"

func TestAttemptStatusHelpers(t *testing.T) {
	for _, s := range []string{AttemptPendingAck, AttemptRunning} {
		if !IsActiveAttempt(s) {
			t.Errorf("%s should be active", s)
		}
		if IsTerminalAttempt(s) {
			t.Errorf("%s should not be terminal", s)
		}
	}
	for _, s := range []string{AttemptSucceeded, AttemptFailed, AttemptAckTimeout, AttemptExecTimeout} {
		if IsActiveAttempt(s) {
			t.Errorf("%s should not be active", s)
		}
		if !IsTerminalAttempt(s) {
			t.Errorf("%s should be terminal", s)
		}
	}
}

func TestExecutionStatusHelpers(t *testing.T) {
	if IsTerminalExecution(ExecutionPending) || IsTerminalExecution(ExecutionRunning) {
		t.Error("pending/running must not be terminal")
	}
	if !IsTerminalExecution(ExecutionSucceeded) || !IsTerminalExecution(ExecutionFailed) {
		t.Error("succeeded/failed must be terminal")
	}
}
