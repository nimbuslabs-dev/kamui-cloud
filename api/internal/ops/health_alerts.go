package ops

import (
	"context"
	"log/slog"
	"time"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
)

const (
	serviceHealthAlertKind = "service_unhealthy"
	serviceAlertCooldown   = 30 * time.Second
)

// RunHealthAlerts reconciles persisted health, so an unhealthy service that
// outlives the coordinator can still raise or resolve an alert after restart.
func (s *Store) RunHealthAlerts(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, time.Second)
		err := s.reconcileHealthAlerts(attempt, time.Now().UTC())
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.Warn("reconcile service health alerts", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Store) reconcileHealthAlerts(ctx context.Context, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Close an alert on recovery or on removal of the active service attempt.
	// Starting/retrying alone does not count as recovery.
	_, err = tx.ExecContext(ctx, `UPDATE alert_events SET state='resolved',resolved_at=?
		WHERE id IN (
			SELECT e.id FROM alert_rules r JOIN alert_events e ON e.rule_id=r.id
			JOIN workloads w ON w.id=e.target AND w.project_id=r.project_id
			WHERE r.kind=? AND e.state='firing' AND e.resolved_at IS NULL
			AND w.state IN (?,?,?,?,?) LIMIT 128
		)`, now.UnixNano(), serviceHealthAlertKind, core.Running, core.Stopped, core.Cancelled, core.Failed, core.Succeeded)
	if err != nil {
		return err
	}
	// The workload state index selects unhealthy workloads directly. Publish
	// and deduplicate in one transaction, keeping the original firing time.
	_, err = tx.ExecContext(ctx, `INSERT INTO alert_events(rule_id,state,target,detail,at)
		SELECT r.id,'firing',w.id,'service health check is failing',? FROM workloads w
		JOIN alert_rules r ON r.project_id=w.project_id AND (r.target='' OR r.target=w.id)
		WHERE w.state=? AND r.kind=? AND r.enabled=1
		AND NOT EXISTS (SELECT 1 FROM alert_events e WHERE e.rule_id=r.id AND e.target=w.id
			AND (e.resolved_at IS NULL OR e.resolved_at>?))
		LIMIT 128`, now.UnixNano(), core.Unhealthy, serviceHealthAlertKind, now.Add(-serviceAlertCooldown).UnixNano())
	if err != nil {
		return err
	}
	return tx.Commit()
}
