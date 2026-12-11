package workflow

import (
	"encoding/json"
	"errors"

	"github.com/flokkit/apptown/internal/apptown/resources"
)

// Runner-owned extension payloads are encoded once at the adapter boundary.
func EncodeOutcome(status StepState, evidence any, extra map[string]any) (StepOutcome, error) {
	body, err := json.Marshal(evidence)
	if err != nil {
		return StepOutcome{}, err
	}
	details, err := json.Marshal(extra)
	if err != nil {
		return StepOutcome{}, err
	}
	return StepOutcome{Status: status, Evidence: body, Details: details}, nil
}

// ErrorOutcome retains typed resource failure until the workflow records it.
func (e *Execution) ErrorOutcome(cause error, evidence map[string]any) (StepOutcome, error) {
	if evidence == nil {
		evidence = map[string]any{}
	}
	evidence["reason"] = cause.Error()
	out, err := EncodeOutcome(StatusError, evidence, nil)
	var blocked *resources.Blocked
	if err == nil && errors.As(cause, &blocked) {
		err = cause
	}
	return out, err
}
