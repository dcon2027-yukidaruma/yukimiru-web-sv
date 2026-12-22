CREATE TABLE history_changes (
  device_id VARCHAR(64) NOT NULL,
  source VARCHAR(16) NOT NULL,
  observed_at DATETIME(6) NOT NULL,
  revision BIGINT UNSIGNED NOT NULL,
  created_revision BIGINT UNSIGNED NOT NULL DEFAULT 0,
  PRIMARY KEY (device_id, source, observed_at),
  KEY history_changes_revision (device_id, source, revision)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TRIGGER readings_changes_insert AFTER INSERT ON readings FOR EACH ROW FOLLOWS readings_history_insert
  INSERT INTO history_changes (device_id, source, observed_at, revision, created_revision)
  SELECT device_id, source, NEW.observed_at, revision, revision FROM history_revisions
  WHERE device_id = NEW.device_id AND source = NEW.source
  ON DUPLICATE KEY UPDATE revision = VALUES(revision), created_revision = VALUES(created_revision);

CREATE TRIGGER readings_changes_update AFTER UPDATE ON readings FOR EACH ROW FOLLOWS readings_history_update
  INSERT INTO history_changes (device_id, source, observed_at, revision, created_revision)
  SELECT device_id, source, OLD.observed_at, revision, 0 FROM history_revisions
    WHERE device_id = OLD.device_id AND source = OLD.source
  UNION ALL
  SELECT device_id, source, NEW.observed_at, revision,
    IF(OLD.device_id = NEW.device_id AND OLD.source = NEW.source AND OLD.observed_at = NEW.observed_at, 0, revision)
    FROM history_revisions
    WHERE device_id = NEW.device_id AND source = NEW.source
  ON DUPLICATE KEY UPDATE revision = VALUES(revision),
    created_revision = IF(VALUES(created_revision) = 0, created_revision, VALUES(created_revision));

CREATE TRIGGER readings_changes_delete AFTER DELETE ON readings FOR EACH ROW FOLLOWS readings_history_delete
  INSERT INTO history_changes (device_id, source, observed_at, revision)
  SELECT device_id, source, OLD.observed_at, revision FROM history_revisions
  WHERE device_id = OLD.device_id AND source = OLD.source
  ON DUPLICATE KEY UPDATE revision = VALUES(revision);
