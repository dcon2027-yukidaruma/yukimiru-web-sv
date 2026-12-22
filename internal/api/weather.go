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
	weatherHourCount  = 24
	weatherDate       = "2006-01-02"
	weatherDateTime   = "2006-01-02T15:04"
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
	Status     string          `json:"status"`
	Location   string          `json:"location"`
	Provider   string          `json:"provider"`
	SourceURL  string          `json:"source_url"`
	FetchedAt  *time.Time      `json:"fetched_at"`
	Days       []WeatherDay    `json:"days"`
	Current    *WeatherCurrent `json:"current"`
	Hours      []WeatherHour   `json:"hours"`
	LaterHours []WeatherHour   `json:"later_hours"`
}

// Current conditions are a regional weather-model estimate, not a sensor reading.
type WeatherCurrent struct {
	Time         time.Time `json:"time"`
	WeatherCode  *int      `json:"weather_code"`
	TemperatureC *float64  `json:"temperature_c"`
	WindSpeedMS  *float64  `json:"wind_speed_m_s"`
	WindGustMS   *float64  `json:"wind_gust_m_s"`
}

// The timestamp is the end of the hour for amounts and precipitation probability.
type WeatherHour struct {
	Time                            time.Time `json:"time"`
	WeatherCode                     *int      `json:"weather_code"`
	TemperatureC                    *float64  `json:"temperature_c"`
	SnowfallCM                      *float64  `json:"snowfall_cm"`
	PrecipitationProbabilityPercent *float64  `json:"precipitation_probability_percent"`
	WindGustMS                      *float64  `json:"wind_gust_m_s"`
}

// WeatherService shares a forecast cache and the upstream request budget across
// every dashboard visitor. The cache belongs to this running API instance.
type WeatherService struct {
	client      *http.Client
	endpoint    string
	mu          sync.Mutex
	lastGood    WeatherForecast
	nextAttempt time.Time
	refreshing  chan struct{}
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
		SourceURL: weatherSourceURL, Days: []WeatherDay{}, Hours: []WeatherHour{}, LaterHours: []WeatherHour{},
	}
}

func upcomingWeather(forecast WeatherForecast, now time.Time) WeatherForecast {
	for len(forecast.Hours) > 0 && !forecast.Hours[0].Time.After(now) {
		forecast.Hours = forecast.Hours[1:]
	}
	if len(forecast.Hours) > weatherHourCount {
		forecast.LaterHours = forecast.Hours[weatherHourCount:]
		forecast.Hours = forecast.Hours[:weatherHourCount]
	}
	return forecast
}

func cachedWeather(last WeatherForecast, now time.Time) WeatherForecast {
	today := now.In(jst).Format(weatherDate)
	if last.FetchedAt != nil && now.Sub(*last.FetchedAt) < weatherFreshFor && last.Days[0].Date == today {
		return upcomingWeather(last, now)
	}
	if last.FetchedAt != nil && now.Sub(*last.FetchedAt) <= weatherStaleFor {
		last.Status = "stale"
		for len(last.Days) > 0 && last.Days[0].Date < today {
			last.Days = last.Days[1:]
		}
		if len(last.Days) > 0 {
			return upcomingWeather(last, now)
		}
	}
	return emptyForecast()
}

func (service *WeatherService) get(ctx context.Context, now time.Time) WeatherForecast {
	service.mu.Lock()
	cached := cachedWeather(service.lastGood, now)
	if cached.Status == "fresh" {
		service.mu.Unlock()
		return cached
	}
	if refreshing := service.refreshing; refreshing != nil {
		service.mu.Unlock()
		// During an upstream refresh serve the usable previous forecast without
		// queuing visitors behind a potentially slow external request.
		if cached.Status == "stale" {
			return cached
		}
		select {
		case <-refreshing:
			service.mu.Lock()
			defer service.mu.Unlock()
			return cachedWeather(service.lastGood, now)
		case <-ctx.Done():
			return cached
		}
	}
	if now.Before(service.nextAttempt) {
		service.mu.Unlock()
		return cached
	}
	service.nextAttempt = now.Add(weatherRetryAfter)
	service.refreshing = make(chan struct{})
	service.mu.Unlock()

	result, err := service.fetch(ctx, now)
	service.mu.Lock()
	defer service.mu.Unlock()
	defer func() {
		close(service.refreshing)
		service.refreshing = nil
	}()
	if err == nil {
		at := now.UTC()
		result.Status = "fresh"
		result.FetchedAt = &at
		service.lastGood = result
		return upcomingWeather(result, now)
	}
	slog.Warn("weather forecast refresh failed", "error", err)
	return cached
}

func (service *WeatherService) fetch(ctx context.Context, now time.Time) (WeatherForecast, error) {
	// A visitor navigating away must not cancel the refresh used by other
	// visitors. The dedicated deadline bounds upstream I/O independently.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), weatherTimeout)
	defer cancel()
	query := url.Values{
		"latitude": {"37.45"}, "longitude": {"138.85"},
		"timezone": {"Asia/Tokyo"}, "forecast_days": {"7"},
		"temperature_unit": {"celsius"}, "wind_speed_unit": {"ms"},
		"daily":   {"weather_code,temperature_2m_min,temperature_2m_max,snowfall_sum,precipitation_probability_max,wind_gusts_10m_max"},
		"current": {"weather_code,temperature_2m,wind_speed_10m,wind_gusts_10m"},
		"hourly":  {"weather_code,temperature_2m,snowfall,precipitation_probability,wind_gusts_10m"},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, service.endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return WeatherForecast{}, err
	}
	response, err := service.client.Do(request)
	if err != nil {
		return WeatherForecast{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return WeatherForecast{}, fmt.Errorf("provider HTTP status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, weatherBodyLimit+1))
	if err != nil {
		return WeatherForecast{}, err
	}
	if len(body) > weatherBodyLimit {
		return WeatherForecast{}, errors.New("provider response exceeds limit")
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
	CurrentUnits map[string]string `json:"current_units"`
	Current      struct {
		Time        string   `json:"time"`
		WeatherCode *int     `json:"weather_code"`
		Temperature *float64 `json:"temperature_2m"`
		WindSpeed   *float64 `json:"wind_speed_10m"`
		WindGust    *float64 `json:"wind_gusts_10m"`
	} `json:"current"`
	HourlyUnits map[string]string `json:"hourly_units"`
	Hourly      struct {
		Times                    []string   `json:"time"`
		WeatherCode              []*int     `json:"weather_code"`
		Temperature              []*float64 `json:"temperature_2m"`
		Snowfall                 []*float64 `json:"snowfall"`
		PrecipitationProbability []*float64 `json:"precipitation_probability"`
		WindGust                 []*float64 `json:"wind_gusts_10m"`
	} `json:"hourly"`
}

func parseWeather(body []byte, now time.Time) (WeatherForecast, error) {
	var response openMeteoResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return WeatherForecast{}, err
	}
	if response.Timezone != "Asia/Tokyo" || response.UTCOffset != 9*60*60 {
		return WeatherForecast{}, errors.New("unexpected forecast timezone")
	}
	result := emptyForecast()
	days, err := parseWeatherDays(response, now)
	if err != nil {
		return WeatherForecast{}, err
	}
	result.Days = days
	result.Current, err = parseWeatherCurrent(response, now)
	if err != nil {
		return WeatherForecast{}, err
	}
	result.Hours, err = parseWeatherHours(response, now)
	if err != nil {
		return WeatherForecast{}, err
	}
	return result, nil
}

func parseWeatherDays(response openMeteoResponse, now time.Time) ([]WeatherDay, error) {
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

func parseWeatherCurrent(response openMeteoResponse, now time.Time) (*WeatherCurrent, error) {
	for name, unit := range map[string]string{
		"time": "iso8601", "weather_code": "wmo code", "temperature_2m": "°C", "wind_speed_10m": "m/s", "wind_gusts_10m": "m/s",
	} {
		if response.CurrentUnits[name] != unit {
			return nil, fmt.Errorf("unexpected current weather unit for %s", name)
		}
	}
	current := response.Current
	at, err := time.ParseInLocation(weatherDateTime, current.Time, jst)
	if err != nil || at.Before(now.Add(-time.Hour)) || at.After(now.Add(time.Hour)) {
		return nil, errors.New("unexpected current weather time")
	}
	if !validWeatherCode(current.WeatherCode) || !optionalRange(current.Temperature, -100, 100) ||
		!optionalRange(current.WindSpeed, 0, 150) || !optionalRange(current.WindGust, 0, 150) {
		return nil, errors.New("invalid current weather values")
	}
	return &WeatherCurrent{at, current.WeatherCode, current.Temperature, current.WindSpeed, current.WindGust}, nil
}

func parseWeatherHours(response openMeteoResponse, now time.Time) ([]WeatherHour, error) {
	for name, unit := range map[string]string{
		"time": "iso8601", "weather_code": "wmo code", "temperature_2m": "°C",
		"snowfall": "cm", "precipitation_probability": "%", "wind_gusts_10m": "m/s",
	} {
		if response.HourlyUnits[name] != unit {
			return nil, fmt.Errorf("unexpected hourly forecast unit for %s", name)
		}
	}
	hourly := response.Hourly
	count := weatherDayCount * weatherHourCount
	for _, length := range []int{len(hourly.Times), len(hourly.WeatherCode), len(hourly.Temperature), len(hourly.Snowfall), len(hourly.PrecipitationProbability), len(hourly.WindGust)} {
		if length != count {
			return nil, errors.New("incomplete hourly forecast series")
		}
	}
	local := now.In(jst)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, jst)
	result := make([]WeatherHour, count)
	for i, value := range hourly.Times {
		at := midnight.Add(time.Duration(i) * time.Hour)
		if value != at.Format(weatherDateTime) {
			return nil, errors.New("unexpected hourly forecast time")
		}
		hour := WeatherHour{at, hourly.WeatherCode[i], hourly.Temperature[i], hourly.Snowfall[i], hourly.PrecipitationProbability[i], hourly.WindGust[i]}
		if !validWeatherCode(hour.WeatherCode) || !optionalRange(hour.TemperatureC, -100, 100) ||
			!optionalRange(hour.SnowfallCM, 0, 1000) || !optionalRange(hour.PrecipitationProbabilityPercent, 0, 100) ||
			!optionalRange(hour.WindGustMS, 0, 150) {
			return nil, errors.New("invalid hourly forecast values")
		}
		result[i] = hour
	}
	return result, nil
}

func validWeatherCode(code *int) bool {
	return code == nil || (*code >= 0 && *code <= 99)
}

func optionalRange(value *float64, min, max float64) bool {
	return value == nil || (*value >= min && *value <= max)
}

func validWeatherDay(day WeatherDay) bool {
	return validWeatherCode(day.WeatherCode) &&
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
