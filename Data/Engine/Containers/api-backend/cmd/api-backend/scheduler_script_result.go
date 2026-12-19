package main

import (
	"context"
	"database/sql"
)

// The scheduler creates each link before dispatch. Socket-supplied run IDs
// never select a run. Lock activities in ID order so a concurrent receipt and
// an expiration have a single order even if the original worker has gone away.
func scheduledActivityResult(ctx context.Context, tx *sql.Tx, runID int64) (string, int64, error) {
	rows, err := tx.QueryContext(ctx, `
        SELECT l.component_kind,h.id,h.status,h.finished_at,h.metadata_json,
               CASE WHEN l.component_kind='script' AND octet_length(h.stdout)<=262144 THEN h.stdout END,
               CASE WHEN l.component_kind='script' AND octet_length(h.stderr)<=262144 THEN h.stderr END
        FROM engine.scheduled_job_run_activity l
        JOIN engine.activity_history h ON h.id=l.activity_id
        WHERE l.run_id=$1 ORDER BY h.id FOR UPDATE OF h`, runID)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	result := scheduledStatusSkipped
	var finished int64
	hasComponent := false
	for rows.Next() {
		var kind, status, metadata, stdout, stderr sql.NullString
		var id int64
		var at sql.NullInt64
		if err := rows.Scan(&kind, &id, &status, &at, &metadata, &stdout, &stderr); err != nil {
			return "", 0, err
		}
		if !at.Valid || at.Int64 <= 0 {
			return "", 0, nil
		}
		receipt, valid := committedWorkerReceipt(id, metadata.String)
		if (kind.String != "script" && kind.String != "ansible") || !valid {
			return "", 0, nil
		}
		if kind.String == "script" && receipt != nil {
			if receipt.kind != "quick_job_run" || receipt.agent == "" || !stdout.Valid || !stderr.Valid {
				return "", 0, nil
			}
			digest, err := schedulerTerminalReceiptDigest(id, status.String, stdout.String, stderr.String, receipt.token)
			if err != nil || digest != receipt.digest {
				return "", 0, nil
			}
		}
		hasComponent = true
		switch normalizeActivityStatus(status.String, "") {
		case scheduledStatusFailed:
			result = scheduledStatusFailed
		case scheduledStatusTimedOut:
			if result != scheduledStatusFailed {
				result = scheduledStatusTimedOut
			}
		case scheduledStatusWarning:
			if result == scheduledStatusSkipped || result == scheduledStatusSuccess {
				result = scheduledStatusWarning
			}
		case scheduledStatusSuccess:
			if result == scheduledStatusSkipped {
				result = scheduledStatusSuccess
			}
		case scheduledStatusSkipped:
		default:
			return "", 0, nil
		}
		if at.Int64 > finished {
			finished = at.Int64
		}
	}
	if err := rows.Err(); err != nil {
		return "", 0, err
	}
	if !hasComponent {
		return "", 0, nil
	}
	// Another queued component can still add its first activity link.
	var pending bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM engine.job_scheduler_work_items WHERE run_id=$1 AND status IN ($2,$3))`, runID, workStatusQueued, workStatusRunning).Scan(&pending)
	if err != nil || pending {
		return "", 0, err
	}
	return result, finished, nil
}
