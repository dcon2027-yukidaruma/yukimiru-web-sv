package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	weatherEndpoint   = "https://api.open-meteo.com/v1/forecast"
	weatherLocation   = "新潟県長岡市周辺"
	weatherProvider   = "Open-Meteo"
	weatherSourceURL  = "https://open-meteo.com/"
	weatherFreshFor   = 30 * time.Minute
	weatherRetryAfter = time.Minute
	weatherStaleFor   = 24 * time.Hour
	weatherTimeout    = 5 * time.Second
	weatherBodyLimit  = 64 << 10
	weatherDayCount   = 7
	weatherDate       = "2006-01-02"
)

// WeatherDay describes a local calendar day's forecast. A null value is missing
// from the provider; it never means zero observed snowfall or precipitation.
type WeatherDay struct {
	Date                            string   `json:"date"`
	WeatherCode                     *int     `json:"weather_code"`
	TemperatureMinC                 *float64 `json:"temperature_min_c"`
	TemperatureMaxC                 *float64 `json:"temperature_max_c"`
	SnowfallCM                      *float64 `json:"snowfall_cm"`
	PrecipitationProbabilityPercent *float64 `json:"precipitation_probability_percent"`
	WindGustMaxMS                   *float64 `json:"wind_gust_max_m_s"`
}

type WeatherForecast struct {
	Status    string       `json:"status"`
	Location  string       `json:"location"`
	Provider  string       `json:"provider"`
	SourceURL string       `json:"source_url"`
	FetchedAt *time.Time   `json:"fetched_at"`
	Days      []WeatherDay `json:"days"`
}

// WeatherService shares a forecast cache and the upstream request budget across
// every dashboard visitor. The cache belongs to this running API instance.
type WeatherService struct {
	client      *http.Client
	endpoint    string
	mu          sync.Mutex
	lastGood    WeatherForecast
	nextAttempt time.Time
}

func NewWeatherService() *WeatherService {
	return &WeatherService{
		client:   &http.Client{Timeout: weatherTimeout},
		endpoint: weatherEndpoint,
	}
}

func emptyForecast() WeatherForecast {
	return WeatherForecast{
		Status: "unavailable", Location: weatherLocation, Provider: weatherProvider,
		SourceURL: weatherSourceURL, Days: []WeatherDay{},
	}
}

func (service *WeatherService) get(ctx context.Context, now time.Time) WeatherForecast {
	service.mu.Lock()
	defer service.mu.Unlock()
	today := now.In(jst).Format(weatherDate)
	last := service.lastGood
	if last.FetchedAt != nil && now.Sub(*last.FetchedAt) < weatherFreshFor && last.Days[0].Date == today {
		return last
	}
	if !now.Before(service.nextAttempt) {
		service.nextAttempt = now.Add(weatherRetryAfter)
		days, err := service.fetch(ctx, now)
		if err == nil {
			at := now.UTC()
			result := emptyForecast()
			result.Status = "fresh"
			result.FetchedAt = &at
			result.Days = days
			service.lastGood = result
			return result
		}
		slog.Warn("weather forecast refresh failed", "error", err)
	}
	if last.FetchedAt != nil && now.Sub(*last.FetchedAt) <= weatherStaleFor {
		last.Status = "stale"
		for len(last.Days) > 0 && last.Days[0].Date < today {
			last.Days = last.Days[1:]
		}
		if len(last.Days) > 0 {
			return last
		}
	}
	return emptyForecast()
}

func (service *WeatherService) fetch(ctx context.Context, now time.Time) ([]WeatherDay, error) {
	// A visitor navigating away must not cancel the refresh used by other
	// visitors. The dedicated deadline bounds upstream I/O independently.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), weatherTimeout)
	defer cancel()
	query := url.Values{
		"latitude": {"37.45"}, "longitude": {"138.85"},
		"timezone": {"Asia/Tokyo"}, "forecast_days": {"7"},
		"temperature_unit": {"celsius"}, "wind_speed_unit": {"ms"},
		"daily": {"weather_code,temperature_2m_min,temperature_2m_max,snowfall_sum,precipitation_probability_max,wind_gusts_10m_max"},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, service.endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	response, err := service.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("provider HTTP status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, weatherBodyLimit+1))
	if err != nil {
		return nil, err
	}
	if len(body) > weatherBodyLimit {
		return nil, errors.New("provider response exceeds limit")
	}
	return parseWeather(body, now)
}

type openMeteoResponse struct {
	UTCOffset int               `json:"utc_offset_seconds"`
	Timezone  string            `json:"timezone"`
	Units     map[string]string `json:"daily_units"`
	Daily     struct {
		Dates                    []string   `json:"time"`
		WeatherCode              []*int     `json:"weather_code"`
		TemperatureMin           []*float64 `json:"temperature_2m_min"`
		TemperatureMax           []*float64 `json:"temperature_2m_max"`
		Snowfall                 []*float64 `json:"snowfall_sum"`
		PrecipitationProbability []*float64 `json:"precipitation_probability_max"`
		WindGust                 []*float64 `json:"wind_gusts_10m_max"`
	} `json:"daily"`
}

func parseWeather(body []byte, now time.Time) ([]WeatherDay, error) {
	var response openMeteoResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	if response.Timezone != "Asia/Tokyo" || response.UTCOffset != 9*60*60 {
		return nil, errors.New("unexpected forecast timezone")
	}
	for name, unit := range map[string]string{
		"time": "iso8601", "weather_code": "wmo code", "temperature_2m_min": "°C",
		"temperature_2m_max": "°C", "snowfall_sum": "cm", "precipitation_probability_max": "%", "wind_gusts_10m_max": "m/s",
	} {
		if response.Units[name] != unit {
			return nil, fmt.Errorf("unexpected forecast unit for %s", name)
		}
	}
	daily := response.Daily
	for _, count := range []int{len(daily.Dates), len(daily.WeatherCode), len(daily.TemperatureMin), len(daily.TemperatureMax), len(daily.Snowfall), len(daily.PrecipitationProbability), len(daily.WindGust)} {
		if count != weatherDayCount {
			return nil, errors.New("incomplete daily forecast series")
		}
	}
	result := make([]WeatherDay, weatherDayCount)
	available := false
	for i, date := range daily.Dates {
		if date != now.In(jst).AddDate(0, 0, i).Format(weatherDate) {
			return nil, errors.New("unexpected forecast date")
		}
		day := WeatherDay{date, daily.WeatherCode[i], daily.TemperatureMin[i], daily.TemperatureMax[i], daily.Snowfall[i], daily.PrecipitationProbability[i], daily.WindGust[i]}
		if !validWeatherDay(day) {
			return nil, errors.New("invalid daily forecast values")
		}
		result[i] = day
		available = available || day.WeatherCode != nil || day.TemperatureMinC != nil || day.TemperatureMaxC != nil || day.SnowfallCM != nil || day.PrecipitationProbabilityPercent != nil || day.WindGustMaxMS != nil
	}
	if !available {
		return nil, errors.New("provider daily forecast has no values")
	}
	return result, nil
}

func optionalRange(value *float64, min, max float64) bool {
	return value == nil || (*value >= min && *value <= max)
}

func validWeatherDay(day WeatherDay) bool {
	return (day.WeatherCode == nil || (*day.WeatherCode >= 0 && *day.WeatherCode <= 99)) &&
		optionalRange(day.TemperatureMinC, -100, 100) && optionalRange(day.TemperatureMaxC, -100, 100) &&
		(day.TemperatureMinC == nil || day.TemperatureMaxC == nil || *day.TemperatureMinC <= *day.TemperatureMaxC) &&
		optionalRange(day.SnowfallCM, 0, 1000) && optionalRange(day.PrecipitationProbabilityPercent, 0, 100) &&
		optionalRange(day.WindGustMaxMS, 0, 150)
}

func (server Server) weather(w http.ResponseWriter, r *http.Request) {
	if server.Weather == nil {
		writeJSON(w, http.StatusOK, emptyForecast())
		return
	}
	writeJSON(w, http.StatusOK, server.Weather.get(r.Context(), server.Now()))
}
