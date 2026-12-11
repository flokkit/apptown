package workflow

import (
	"context"
	"encoding/json"
	"time"

	"github.com/flokkit/apptown/internal/apptown/resources"
	"github.com/flokkit/apptown/internal/apptown/workflow/internal/workflowsql"
	"github.com/flokkit/apptown/internal/ids"
)

type blockedStep struct {
	ID      ids.ID
	Attempt int64
	At      time.Time
	Block   resources.Blocked
}

func hasResourceBlock(raw json.RawMessage) bool {
	var e struct {
		BlockedOn *resources.Blocked `json:"blockedOn"`
	}
	return json.Unmarshal(raw, &e) == nil && e.BlockedOn != nil
}

// BlockedSteps returns settled steps only in an open run's current stage.
func (s *Service) BlockedSteps(ctx context.Context) ([]blockedStep, error) {
	if _, err := s.require(ctx, operationPermission{Action: actionIdentify}); err != nil {
		return nil, err
	}
	rows, err := workflowsql.New(s.db.SQL()).BlockedSteps(ctx)
	if err != nil {
		return nil, err
	}
	out := []blockedStep{}
	for _, r := range rows {
		var e struct {
			BlockedOn *resources.Blocked `json:"blockedOn"`
		}
		if err := json.Unmarshal(r.EvidenceJson, &e); err != nil {
			return nil, err
		}
		if e.BlockedOn != nil && r.FinishedAt.Valid {
			out = append(out, blockedStep{ID: r.ID, Attempt: r.Attempt, At: r.FinishedAt.Time, Block: *e.BlockedOn})
		}
	}
	return out, nil
}

// RetryBlocked uses the same admitted retry as a person's command. The original
// blocked attempt is checked again under the retry lock before it is reset.
func (s *Service) RetryBlocked(ctx context.Context, b blockedStep) error {
	_, err := s.RetryStep(ctx, RetryCommand{StepID: b.ID, blockedAttempt: b.Attempt})
	return err
}
