package coord

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/getsounder/sounder-gateway/internal/archive"
)

func (c *Coordinator) StoreSessionTurn(ctx context.Context, workerID, sessionID, archiveKey string, turn archive.Turn) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var sessionWorker string
	if err := tx.QueryRowContext(ctx, `SELECT worker_id FROM sessions WHERE id=$1`, sessionID).Scan(&sessionWorker); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("session not found")
		}
		return fmt.Errorf("verify session worker: %w", err)
	}
	if sessionWorker != workerID {
		return fmt.Errorf("session does not belong to worker")
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
		return err
	}
	var turnNo int64
	err = tx.QueryRowContext(ctx, `SELECT turn_no FROM session_turns WHERE session_id=$1 AND worker_id=$2 AND turn_id=$3`, sessionID, workerID, turn.TurnID).Scan(&turnNo)
	if err == sql.ErrNoRows {
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*)+1 FROM session_turns
WHERE session_id=$1 AND (started_at < $2 OR (started_at=$2 AND turn_id < $3))`, sessionID, turn.StartedAt, turn.TurnID).Scan(&turnNo); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE session_turns SET turn_no=turn_no+1 WHERE session_id=$1 AND turn_no >= $2`, sessionID, turnNo); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO session_turns (
 worker_id,session_id,turn_id,turn_no,status,started_at,completed_at,user_input,final_output,model,
 input_tokens,output_tokens,total_tokens,cache_read_tokens,cache_write_tokens,token_usage_status,
 message_count,tool_call_count,model_call_count,archive_key,archive_size,archive_checksum,archive_format_version,archived_at,updated_at
) VALUES ($1,$2,$3,$4,'archived',$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,now(),now())
ON CONFLICT (worker_id,session_id,turn_id) DO UPDATE SET
 status='archived',started_at=EXCLUDED.started_at,completed_at=EXCLUDED.completed_at,
 user_input=EXCLUDED.user_input,final_output=EXCLUDED.final_output,model=EXCLUDED.model,
 input_tokens=EXCLUDED.input_tokens,output_tokens=EXCLUDED.output_tokens,total_tokens=EXCLUDED.total_tokens,
 cache_read_tokens=EXCLUDED.cache_read_tokens,cache_write_tokens=EXCLUDED.cache_write_tokens,
 token_usage_status=EXCLUDED.token_usage_status,message_count=EXCLUDED.message_count,
 tool_call_count=EXCLUDED.tool_call_count,model_call_count=EXCLUDED.model_call_count,
 archive_key=EXCLUDED.archive_key,archive_size=EXCLUDED.archive_size,archive_checksum=EXCLUDED.archive_checksum,
 archive_format_version=EXCLUDED.archive_format_version,archived_at=now(),updated_at=now()`,
		workerID, sessionID, turn.TurnID, turnNo, turn.StartedAt, turn.CompletedAt, turn.UserInput, turn.FinalOutput, turn.Model,
		turn.InputTokens, turn.OutputTokens, turn.TotalTokens, turn.CacheReadTokens, turn.CacheWriteTokens, turn.TokenUsageStatus,
		turn.MessageCount, turn.ToolCallCount, turn.ModelCallCount, archiveKey, turn.ArchiveSize, turn.ArchiveChecksum, turn.ArchiveFormatVersion)
	if err != nil {
		return fmt.Errorf("upsert session turn: %w", err)
	}
	return tx.Commit()
}

func (c *Coordinator) DeleteSessionTurns(ctx context.Context, workerID, sessionID string) error {
	_, err := c.db.ExecContext(ctx, `DELETE FROM session_turns WHERE worker_id=$1 AND session_id=$2`, workerID, sessionID)
	return err
}
