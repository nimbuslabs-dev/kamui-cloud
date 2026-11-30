ALTER TABLE deployments ADD COLUMN candidate_revision INTEGER NOT NULL DEFAULT 0;

-- Earlier releases advanced current_revision before readiness. Preserve only
-- the established healthy route and continue supervising a pending candidate.
UPDATE deployments
SET candidate_revision = CASE
        WHEN current_revision != healthy_revision AND EXISTS (
            SELECT 1 FROM deployment_revisions r
            WHERE r.deployment_id = deployments.id AND r.revision = deployments.current_revision
              AND r.workload_id != '' AND deployments.state NOT IN ('stopped','stopping')
        ) THEN current_revision ELSE 0 END,
    current_revision = healthy_revision;

CREATE INDEX deployment_candidates ON deployments(id) WHERE candidate_revision <> 0;
ALTER TABLE deployment_revisions ADD COLUMN last_healthy_at INTEGER NOT NULL DEFAULT 0;
UPDATE deployment_revisions SET last_healthy_at=created_at
WHERE revision=(SELECT healthy_revision FROM deployments WHERE id=deployment_id);
