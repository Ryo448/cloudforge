ALTER TABLE snapshot_settings ADD COLUMN provider TEXT NOT NULL DEFAULT 'google_drive';

CREATE TABLE snapshot_history_new (
    provider TEXT NOT NULL DEFAULT 'google_drive',
    account_id TEXT NOT NULL,
    origin_folder TEXT NOT NULL,
    drive_id TEXT NOT NULL,
    metadata TEXT NOT NULL,
    PRIMARY KEY (provider, account_id, drive_id)
);
INSERT INTO snapshot_history_new(provider, account_id, origin_folder, drive_id, metadata)
SELECT 'google_drive', account_id, origin_folder, drive_id, metadata FROM snapshot_history;
DROP TABLE snapshot_history;
ALTER TABLE snapshot_history_new RENAME TO snapshot_history;
CREATE INDEX snapshot_history_folder ON snapshot_history(provider, account_id, origin_folder);

CREATE TABLE snapshot_retention_new (
    database_id TEXT NOT NULL REFERENCES hosted_databases(id) ON DELETE CASCADE,
    provider TEXT NOT NULL DEFAULT 'google_drive',
    account_id TEXT NOT NULL,
    retry_at INTEGER NOT NULL,
    PRIMARY KEY (database_id, provider, account_id)
);
INSERT INTO snapshot_retention_new(database_id, provider, account_id, retry_at)
SELECT database_id, 'google_drive', account_id, retry_at FROM snapshot_retention;
DROP TABLE snapshot_retention;
ALTER TABLE snapshot_retention_new RENAME TO snapshot_retention;
