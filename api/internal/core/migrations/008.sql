CREATE TABLE training_metric_imports (
    training_id TEXT NOT NULL REFERENCES training_jobs(id) ON DELETE CASCADE,
    artifact_id TEXT NOT NULL REFERENCES artifacts(id) ON DELETE CASCADE,
    lines INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (training_id, artifact_id)
);
