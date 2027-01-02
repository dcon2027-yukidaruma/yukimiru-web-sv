package api

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"time"
)

const (
	cameraSnowSource    = "camera_estimate"
	cameraSnowTarget    = "far_edge_center"
	cameraSnowValidity  = 3 * time.Minute
	maxCameraSnowExport = 16 << 10
)

// Only fields intended for the public API are decoded from the private export.
type cameraSnowReading struct {
	DeviceID   string     `json:"device_id"`
	Source     string     `json:"source"`
	Target     string     `json:"target"`
	Status     string     `json:"status"`
	DepthCM    *float64   `json:"depth_cm"`
	ObservedAt *time.Time `json:"observed_at"`
	ValidUntil *time.Time `json:"valid_until"`
	Reason     string     `json:"reason,omitempty"`
}

func (server Server) cameraSnowEstimate(w http.ResponseWriter, _ *http.Request) {
	reading := cameraSnowReading{
		DeviceID: DefaultDevice,
		Source:   cameraSnowSource,
		Target:   cameraSnowTarget,
		Status:   "unavailable",
	}
	if server.CameraSnowEstimateFile != "" {
		if result, ok := readCameraSnowEstimate(server.CameraSnowEstimateFile, server.Now); ok {
			reading = result
		}
	}
	writeJSON(w, http.StatusOK, reading)
}

func readCameraSnowEstimate(path string, now func() time.Time) (cameraSnowReading, bool) {
	var reading cameraSnowReading
	file, err := os.Open(path)
	if err != nil {
		return reading, false
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxCameraSnowExport {
		return reading, false
	}
	data, err := io.ReadAll(io.LimitReader(file, maxCameraSnowExport+1))
	if err != nil || len(data) > maxCameraSnowExport || json.Unmarshal(data, &reading) != nil {
		return reading, false
	}

	if reading.DeviceID != DefaultDevice || reading.Source != cameraSnowSource ||
		reading.Target != cameraSnowTarget || reading.Status != "provisional" ||
		reading.DepthCM == nil || *reading.DepthCM < 0 ||
		reading.ObservedAt == nil || reading.ValidUntil == nil {
		return reading, false
	}
	_, observedOffset := reading.ObservedAt.Zone()
	_, validOffset := reading.ValidUntil.Zone()
	current := now()
	if observedOffset != 0 || validOffset != 0 || reading.ObservedAt.After(current) ||
		!current.Before(*reading.ValidUntil) ||
		reading.ValidUntil.After(reading.ObservedAt.Add(cameraSnowValidity)) {
		return reading, false
	}
	if reading.Reason != "extrapolated" {
		reading.Reason = ""
	}
	return reading, true
}
