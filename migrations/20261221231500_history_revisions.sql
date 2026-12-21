CREATE TABLE history_revisions (
  device_id VARCHAR(64) NOT NULL,
  source VARCHAR(16) NOT NULL,
  revision BIGINT UNSIGNED NOT NULL DEFAULT 1,
  PRIMARY KEY (device_id, source)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

INSERT INTO history_revisions (device_id, source)
SELECT DISTINCT device_id, source FROM readings;

CREATE TRIGGER readings_history_insert AFTER INSERT ON readings FOR EACH ROW
  INSERT INTO history_revisions (device_id, source) VALUES (NEW.device_id, NEW.source)
  ON DUPLICATE KEY UPDATE revision = revision + 1;

CREATE TRIGGER readings_history_update AFTER UPDATE ON readings FOR EACH ROW
  INSERT INTO history_revisions (device_id, source) VALUES (OLD.device_id, OLD.source), (NEW.device_id, NEW.source)
  ON DUPLICATE KEY UPDATE revision = revision + 1;

CREATE TRIGGER readings_history_delete AFTER DELETE ON readings FOR EACH ROW
  INSERT INTO history_revisions (device_id, source) VALUES (OLD.device_id, OLD.source)
  ON DUPLICATE KEY UPDATE revision = revision + 1;
