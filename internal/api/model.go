package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"time"
)

const (
	SourceMeasured   = "measured"
	SourceSimulation = "simulation"
	DefaultDevice    = "roof-01"
	staleAfter       = 10 * time.Minute
)

var (
	sensors       = []string{"ads1115", "ds18b20", "uart", "hx711_10kg", "hx711_5kg", "hc_sr04", "am2302"}
	devicePattern = regexp.MustCompile("^[a-zA-Z0-9._-]{1,64}$")
	jst           = time.FixedZone("JST", 9*60*60)
)

type Reading struct {
	Status string         `json:"status"`
	Values map[string]any `json:"values,omitempty"`
	Error  string         `json:"error,omitempty"`
}

type Sample struct {
	DeviceID   string             `json:"device_id"`
	ObservedAt time.Time          `json:"observed_at"`
	Source     string             `json:"source"`
	Readings   map[string]Reading `json:"readings"`
}

type Candidate struct {
	Date        string `json:"date"`
	Status      string `json:"status"`
	Reason      string `json:"reason"`
	Source      string `json:"source"`
	Uncertainty string `json:"uncertainty"`
}

type Dashboard struct {
	ServerTime        time.Time         `json:"server_time"`
	DeviceID          string            `json:"device_id"`
	Source            string            `json:"source"`
	Latest            *Sample           `json:"latest"`
	History           []Sample          `json:"history"`
	Stale             bool              `json:"stale"`
	SensorStates      map[string]string `json:"sensor_states"`
	Candidates        []Candidate       `json:"candidates"`
	CandidateRevision string            `json:"candidate_revision,omitempty"`
}

func (sample Sample) Stale(now time.Time) bool {
	return now.Sub(sample.ObservedAt) > staleAfter
}

func ValidDeviceID(device string) bool {
	return devicePattern.MatchString(device)
}

// ValidateSelection applies the same device and source rules to ingestion and subscriptions.
func ValidateSelection(device, source string) error {
	if !ValidDeviceID(device) {
		return errors.New("device_id must contain 1–64 ASCII letters, numbers, dots, dashes or underscores")
	}
	if source != SourceMeasured && source != SourceSimulation {
		return errors.New("source must be measured or simulation")
	}
	return nil
}

func validStatus(status string) bool {
	switch status {
	case "ok", "read_error", "not_connected", "disconnected", "miswired", "wiring_error", "uncalibrated", "missing":
		return true
	default:
		return false
	}
}

func (sample *Sample) validate(now time.Time) error {
	if err := ValidateSelection(sample.DeviceID, sample.Source); err != nil {
		return err
	}
	if sample.ObservedAt.Before(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)) || sample.ObservedAt.After(now.Add(5*time.Minute)) {
		return errors.New("observed_at must be between 2000-01-01 and five minutes in the future")
	}
	sample.ObservedAt = sample.ObservedAt.UTC().Truncate(time.Microsecond)
	if sample.Readings == nil {
		return errors.New("readings must be an object")
	}
	for name, reading := range sample.Readings {
		if !devicePattern.MatchString(name) || !validStatus(reading.Status) {
			return fmt.Errorf("invalid sensor or status: %q", name)
		}
		if reading.Status == "ok" && slices.Contains(sensors, name) && sensorState(name, reading) == "read_error" {
			reading.Status = "read_error"
			reading.Error = "sensor values are missing or outside the supported range"
		}
		if reading.Status == "uncalibrated" && slices.Contains(sensors, name) {
			probe := Reading{Status: "ok", Values: reading.Values}
			if sensorState(name, probe) == "read_error" {
				reading.Values = nil
			}
		}
		if reading.Status != "ok" && reading.Status != "uncalibrated" {
			// Never retain a value associated with a failed reading.
			reading.Values = nil
		}
		sample.Readings[name] = reading
	}
	return nil
}

func number(values map[string]any, key string, low, high float64) bool {
	value, ok := values[key].(float64)
	return ok && value >= low && value <= high
}

func integer(values map[string]any, key string, low, high float64) bool {
	value, ok := values[key].(float64)
	return ok && value == math.Trunc(value) && value >= low && value <= high
}

func validADS1115(values map[string]any) bool {
	for _, channel := range []string{"bend_1", "bend_2", "rpr_220"} {
		reading, ok := values[channel].(map[string]any)
		if !ok || !integer(reading, "counts", -32768, 32767) || !number(reading, "volts", -4.096, 4.096) {
			return false
		}
		if math.Abs(reading["volts"].(float64)-reading["counts"].(float64)*4.096/32768) > 0.000001 {
			return false
		}
	}
	return true
}

func sensorState(sensor string, reading Reading) string {
	switch reading.Status {
	case "", "missing":
		return "missing"
	case "disconnected", "not_connected":
		return "not_connected"
	case "miswired", "wiring_error", "read_error":
		return "read_error"
	case "uncalibrated":
		return "uncalibrated"
	}
	switch sensor {
	case "am2302":
		if number(reading.Values, "temperature_c", -40, 80) && number(reading.Values, "humidity_percent", 0, 100) {
			return "ok"
		}
	case "ds18b20":
		if number(reading.Values, "temperature_c", -55, 125) {
			return "ok"
		}
	case "hx711_10kg", "hx711_5kg":
		if integer(reading.Values, "counts", -8388608, 8388607) {
			return "uncalibrated"
		}
	case "hc_sr04":
		if number(reading.Values, "distance_cm", 2, 400) {
			return "uncalibrated"
		}
	case "uart":
		if integer(reading.Values, "distance_mm", 20, 3000) {
			return "uncalibrated"
		}
	case "ads1115":
		if validADS1115(reading.Values) {
			return "uncalibrated"
		}
	}
	return "read_error"
}

func buildDashboard(device, source string, samples []Sample, now time.Time) Dashboard {
	dashboard := Dashboard{
		ServerTime: now.UTC(),
		DeviceID:   device, Source: source, History: samples,
		Stale: true, SensorStates: make(map[string]string, len(sensors)),
	}
	if len(samples) > 0 {
		dashboard.Latest = &samples[len(samples)-1]
		dashboard.Stale = dashboard.Latest.Stale(now)
	} else {
		dashboard.History = []Sample{}
	}
	for _, sensor := range sensors {
		var reading Reading
		if dashboard.Latest != nil {
			reading = dashboard.Latest.Readings[sensor]
		}
		dashboard.SensorStates[sensor] = sensorState(sensor, reading)
	}
	return dashboard
}

// candidates contains an illustrative weather scenario only. The separate real
// forecast endpoint cannot establish removal candidates without calibrated roof-snow data.
func candidates(dashboard Dashboard, now time.Time) []Candidate {
	result := make([]Candidate, 0, 7)
	demo := dashboard.Source == SourceSimulation && !dashboard.Stale && dashboard.SensorStates["am2302"] == "ok"
	for day := 0; day < 7; day++ {
		item := Candidate{
			Date:        now.In(jst).AddDate(0, 0, day).Format("2006-01-02"),
			Status:      "unavailable",
			Source:      "none",
			Reason:      "校正済み屋根雪データが取得できていないため、判定できません。",
			Uncertainty: "降雪・屋根雪の状態や作業の安全性は評価できていません。",
		}
		if demo {
			item.Source = "simulation_forecast"
			item.Uncertainty = "仮定した気象シナリオによる試作です。実際の予報や安全性の評価は含まれません。"
			item.Reason = "デモの仮定では降雪または強風のため、候補から除外しました。"
			if day == 1 || day == 4 {
				item.Status = "candidate"
				item.Reason = "デモの仮定では降雪量が少なく風が弱い日です。模擬の温湿度データも受信しています。"
			}
		}
		result = append(result, item)
	}
	return result
}

// CandidateRevision identifies the slowly changing metadata independently of readings.
func CandidateRevision(candidates []Candidate) string {
	body, _ := json.Marshal(candidates)
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:8])
}
