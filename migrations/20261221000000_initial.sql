CREATE TABLE readings (
  device_id VARCHAR(64) NOT NULL,
  source VARCHAR(16) NOT NULL,
  observed_at DATETIME(6) NOT NULL,
  readings JSON NOT NULL,
  PRIMARY KEY (device_id, source, observed_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
