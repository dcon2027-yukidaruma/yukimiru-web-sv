package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	defaultSnowRemovalThreshold = 1.35
	snowRemovalResponseLimit    = 16 << 10
)

// SnowRemovalService delegates prediction to the separate Python service. A
// small per-process limit keeps its failures from tying up other API handlers.
type SnowRemovalService struct {
	origin string
	client *http.Client
	slots  chan struct{}
}

func NewSnowRemovalService(origin string) (*SnowRemovalService, error) {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") {
		return nil, errors.New("SNOWFALL_PREDICTION_URL must be an HTTP(S) origin")
	}
	u.Path, u.RawPath = "", ""
	return &SnowRemovalService{
		origin: u.String(),
		client: &http.Client{
			Timeout: 3 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		slots: make(chan struct{}, 16),
	}, nil
}

type snowRemovalRequest struct {
	DeviceID    string               `json:"device_id"`
	AsOf        time.Time            `json:"as_of"`
	ThresholdKG float64              `json:"threshold_kg"`
	Source      string               `json:"source,omitempty"`
	Readings    []snowRemovalReading `json:"readings,omitempty"`
}

type snowRemovalReading struct {
	ObservedAt        time.Time `json:"observed_at"`
	DistanceCM        *float64  `json:"distance_cm"`
	ProbeTemperatureC *float64  `json:"probe_temperature_c"`
	AirTemperatureC   *float64  `json:"air_temperature_c"`
	HumidityPercent   *float64  `json:"humidity_percent"`
	SnowMassKG        *float64  `json:"snow_mass_kg"`
}

func (server Server) snowRemoval(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	current := requestedSelection(r)
	if err := ValidateSelection(current.device, current.source); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	threshold := defaultSnowRemovalThreshold
	if raw := r.URL.Query().Get("threshold_kg"); raw != "" {
		var err error
		threshold, err = strconv.ParseFloat(raw, 64)
		if err != nil || !(0.01 <= threshold && threshold <= 15) {
			fail(w, http.StatusBadRequest, "threshold_kg must be between 0.01 and 15")
			return
		}
	}
	service := server.SnowRemoval
	if service == nil {
		fail(w, http.StatusServiceUnavailable, "snow removal recommendation is unavailable")
		return
	}
	select {
	case service.slots <- struct{}{}:
		defer func() { <-service.slots }()
	default:
		w.Header().Set("Retry-After", "1")
		fail(w, http.StatusServiceUnavailable, "snow removal recommendation is busy")
		return
	}

	now := server.Now().In(jst)
	input := snowRemovalRequest{DeviceID: current.device, ThresholdKG: threshold}
	path := "/v1/demo"
	if current.source == SourceSimulation {
		// Keep the reference scenario at the same phase of the local day so
		// candidate slots and the demo threshold behave consistently.
		input.AsOf = time.Date(now.Year(), now.Month(), now.Day(), 6, 0, 0, 0, jst)
		if input.AsOf.After(now) {
			input.AsOf = input.AsOf.AddDate(0, 0, -1)
		}
	} else {
		path = "/v1/recommendation"
		input.Source = SourceMeasured
		input.AsOf = now.Truncate(time.Hour)
		// Measured data are display-only until field validation and calibration
		// records exist. Raw load-cell counts never become a mass estimate here.
		samples, err := readRecentSamples(r.Context(), server.Store, current, true)
		if err != nil {
			server.storageError(w, "latest snow removal inputs", err)
			return
		}
		if len(samples) > 0 {
			input.Readings = []snowRemovalReading{snowRemovalValues(samples[len(samples)-1])}
		}
	}
	if response, err := service.recommend(r.Context(), path, current.source, input); err == nil {
		writeJSON(w, http.StatusOK, response)
		return
	}
	fail(w, http.StatusServiceUnavailable, "snow removal recommendation is unavailable")
}

func snowRemovalValues(sample Sample) snowRemovalReading {
	rangeValue := func(sensor, key string, low, high float64) *float64 {
		reading := sample.Readings[sensor]
		if (reading.Status == "ok" || reading.Status == "uncalibrated") && number(reading.Values, key, low, high) {
			value := reading.Values[key].(float64)
			return &value
		}
		return nil
	}
	distance := rangeValue("hc_sr04", "distance_cm", 2, 400)
	if millimeters := rangeValue("uart", "distance_mm", 20, 3000); millimeters != nil {
		centimeters := *millimeters / 10
		distance = &centimeters
	}
	values := snowRemovalReading{
		ObservedAt:        sample.ObservedAt,
		DistanceCM:        distance,
		ProbeTemperatureC: rangeValue("ds18b20", "temperature_c", -55, 125),
	}
	// On this installation the AM2302 monitors the Raspberry Pi enclosure.
	// Keep its raw readings on the dashboard, separate from outdoor inputs.
	if sample.Source == SourceMeasured && sample.DeviceID == "roof-01" {
		if sample.Readings["ds18b20"].Status != "ok" {
			values.ProbeTemperatureC = nil
		}
		return values
	}
	values.AirTemperatureC = rangeValue("am2302", "temperature_c", -40, 80)
	values.HumidityPercent = rangeValue("am2302", "humidity_percent", 0, 100)
	return values
}

func (service *SnowRemovalService) recommend(ctx context.Context, path, source string, input snowRemovalRequest) (json.RawMessage, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, service.origin+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := service.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("snow removal service returned an error")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, snowRemovalResponseLimit+1))
	if err != nil {
		return nil, err
	}
	var result struct {
		Source string `json:"source"`
		Status string `json:"status"`
	}
	if len(data) > snowRemovalResponseLimit || json.Unmarshal(data, &result) != nil || result.Source != source ||
		(source == SourceMeasured && result.Status != "unavailable") {
		return nil, errors.New("snow removal service returned an invalid result")
	}
	switch result.Status {
	case "unavailable", "candidate", "not_reached", "already_reached", "no_slot":
		return data, nil
	default:
		return nil, errors.New("snow removal service returned an unknown status")
	}
}
