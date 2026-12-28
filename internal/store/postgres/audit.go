package postgres

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
)

func insertAudit(ctx context.Context, tx pgx.Tx, actorID string, executionID int64, fenceToken *int64, eventType string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	b, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO audit_events (actor_id, execution_id, fence_token, event_type, detail)
		VALUES ($1, $2, $3, $4, $5)`, actorID, executionID, fenceToken, eventType, b)
	return err
}
