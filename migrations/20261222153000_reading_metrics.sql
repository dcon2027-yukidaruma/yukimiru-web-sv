-- One definition per supported chart metric. The numeric ID is stable and
-- keeps the time-series keys and secondary indexes compact.
CREATE TABLE history_metrics (
  id TINYINT UNSIGNED NOT NULL,
  name VARCHAR(64) NOT NULL,
  sensor VARCHAR(32) NOT NULL,
  value_path VARCHAR(96) NOT NULL,
  min_value DOUBLE NOT NULL,
  max_value DOUBLE NOT NULL,
  integer_only BOOLEAN NOT NULL,
  uncalibrated BOOLEAN NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY history_metrics_name (name),
  CHECK (min_value <= max_value)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

INSERT INTO history_metrics VALUES
  (1, 'am2302:temperature_c', 'am2302', '$.am2302.values.temperature_c', -40, 80, 0, 0),
  (2, 'am2302:humidity_percent', 'am2302', '$.am2302.values.humidity_percent', 0, 100, 0, 0),
  (3, 'ds18b20:temperature_c', 'ds18b20', '$.ds18b20.values.temperature_c', -55, 125, 0, 0),
  (4, 'hc_sr04:distance_cm', 'hc_sr04', '$.hc_sr04.values.distance_cm', 2, 400, 0, 1),
  (5, 'hx711_10kg:counts', 'hx711_10kg', '$.hx711_10kg.values.counts', -8388608, 8388607, 1, 1),
  (6, 'hx711_5kg:counts', 'hx711_5kg', '$.hx711_5kg.values.counts', -8388608, 8388607, 1, 1),
  (7, 'uart:distance_mm', 'uart', '$.uart.values.distance_mm', 20, 3000, 1, 1),
  (8, 'ads1115:bend_1.volts', 'ads1115', '$.ads1115.values.bend_1.volts', -4.096, 4.096, 0, 1),
  (9, 'ads1115:bend_2.volts', 'ads1115', '$.ads1115.values.bend_2.volts', -4.096, 4.096, 0, 1),
  (10, 'ads1115:rpr_220.volts', 'ads1115', '$.ads1115.values.rpr_220.volts', -4.096, 4.096, 0, 1);

CREATE TABLE reading_metrics (
  device_id VARCHAR(64) NOT NULL,
  source VARCHAR(16) NOT NULL,
  metric_id TINYINT UNSIGNED NOT NULL,
  observed_at DATETIME(6) NOT NULL,
  value DOUBLE NULL,
  state ENUM('ok','uncalibrated','not_connected','read_error','missing') NOT NULL,
  PRIMARY KEY (device_id, source, metric_id, observed_at),
  KEY reading_metrics_state (device_id, source, metric_id, state, observed_at),
  KEY reading_metrics_reading (device_id, source, observed_at),
  CONSTRAINT reading_metrics_reading_fk FOREIGN KEY (device_id, source, observed_at)
    REFERENCES readings (device_id, source, observed_at) ON DELETE CASCADE ON UPDATE CASCADE,
  CONSTRAINT reading_metrics_metric_fk FOREIGN KEY (metric_id) REFERENCES history_metrics (id),
  CHECK ((state IN ('ok','uncalibrated')) = (value IS NOT NULL))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- Derive one scalar value and state per reading/metric. Use the same projection
-- for backfill and for writes from either API version during a rolling release.
CREATE VIEW reading_metric_projection AS
SELECT device_id, source, metric_id, observed_at, value,
  CASE
    WHEN status IS NULL OR status = 'missing' THEN 'missing'
    WHEN status IN ('not_connected','disconnected') THEN 'not_connected'
    WHEN status NOT IN ('ok','uncalibrated') THEN 'read_error'
    WHEN value IS NULL THEN 'missing'
    WHEN status = 'uncalibrated' OR uncalibrated THEN 'uncalibrated'
    ELSE 'ok'
  END AS state
FROM (
  SELECT device_id, source, metric_id, observed_at, status, uncalibrated,
    CASE WHEN status IN ('ok','uncalibrated') AND numeric_value BETWEEN min_value AND max_value
      AND (NOT integer_only OR numeric_value = TRUNCATE(numeric_value,0))
      THEN numeric_value ELSE NULL END AS value
  FROM (
    SELECT device_id, source, metric_id, observed_at, status, min_value, max_value, integer_only, uncalibrated,
      CASE WHEN JSON_TYPE(raw_value) IN ('INTEGER','DOUBLE') THEN CAST(JSON_UNQUOTE(raw_value) AS DOUBLE) ELSE NULL END AS numeric_value
    FROM (
      SELECT r.device_id, r.source, m.id AS metric_id, r.observed_at,
        JSON_UNQUOTE(JSON_EXTRACT(r.readings, CONCAT('$.',m.sensor,'.status'))) AS status,
        JSON_EXTRACT(r.readings,m.value_path) AS raw_value,
        m.min_value, m.max_value, m.integer_only, m.uncalibrated
      FROM readings AS r CROSS JOIN history_metrics AS m
    ) AS raw_metrics
  ) AS numeric_metrics
) AS validated_metrics;

CREATE TRIGGER readings_metrics_insert AFTER INSERT ON readings FOR EACH ROW
  INSERT INTO reading_metrics (device_id,source,metric_id,observed_at,value,state)
  SELECT device_id,source,metric_id,observed_at,value,state FROM reading_metric_projection
  WHERE device_id=NEW.device_id AND source=NEW.source AND observed_at=NEW.observed_at
  ON DUPLICATE KEY UPDATE value=VALUES(value), state=VALUES(state);

CREATE TRIGGER readings_metrics_update AFTER UPDATE ON readings FOR EACH ROW
  INSERT INTO reading_metrics (device_id,source,metric_id,observed_at,value,state)
  SELECT device_id,source,metric_id,observed_at,value,state FROM reading_metric_projection
  WHERE device_id=NEW.device_id AND source=NEW.source AND observed_at=NEW.observed_at
  ON DUPLICATE KEY UPDATE value=VALUES(value), state=VALUES(state);

-- A concurrent write may already have populated a row through the trigger.
-- Keep that row so backfill cannot overwrite a newer projected value.
INSERT INTO reading_metrics (device_id,source,metric_id,observed_at,value,state)
SELECT device_id,source,metric_id,observed_at,value,state FROM reading_metric_projection
ON DUPLICATE KEY UPDATE metric_id=reading_metrics.metric_id;
