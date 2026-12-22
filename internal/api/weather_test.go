package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func pointer[T any](value T) *T { return &value }

func weatherFixture(now time.Time) openMeteoResponse {
	fixture := openMeteoResponse{
		Timezone: "Asia/Tokyo", UTCOffset: 9 * 60 * 60,
		Units: map[string]string{
			"time": "iso8601", "weather_code": "wmo code", "temperature_2m_min": "°C",
			"temperature_2m_max": "°C", "snowfall_sum": "cm", "precipitation_probability_max": "%", "wind_gusts_10m_max": "m/s",
		},
		CurrentUnits: map[string]string{"time": "iso8601", "weather_code": "wmo code", "temperature_2m": "°C", "wind_speed_10m": "m/s", "wind_gusts_10m": "m/s"},
		HourlyUnits:  map[string]string{"time": "iso8601", "weather_code": "wmo code", "temperature_2m": "°C", "snowfall": "cm", "precipitation_probability": "%", "wind_gusts_10m": "m/s"},
	}
	fixture.Current.Time = now.In(jst).Truncate(15 * time.Minute).Format(weatherDateTime)
	fixture.Current.WeatherCode = pointer(73)
	fixture.Current.Temperature = pointer(-2.5)
	fixture.Current.WindSpeed = pointer(4.2)
	local := now.In(jst)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, jst)
	for i := range weatherDayCount * weatherHourCount {
		fixture.Hourly.Times = append(fixture.Hourly.Times, midnight.Add(time.Duration(i)*time.Hour).Format(weatherDateTime))
		fixture.Hourly.WeatherCode = append(fixture.Hourly.WeatherCode, pointer(73))
		fixture.Hourly.Temperature = append(fixture.Hourly.Temperature, pointer(-2.5))
		fixture.Hourly.Snowfall = append(fixture.Hourly.Snowfall, pointer(0.8))
		fixture.Hourly.PrecipitationProbability = append(fixture.Hourly.PrecipitationProbability, pointer(80.0))
		fixture.Hourly.WindGust = append(fixture.Hourly.WindGust, pointer(6.2))
	}
	fixture.Hourly.Snowfall[3] = pointer(0.0)
	fixture.Hourly.PrecipitationProbability[4] = nil
	for i := range weatherDayCount {
		fixture.Daily.Dates = append(fixture.Daily.Dates, now.In(jst).AddDate(0, 0, i).Format(weatherDate))
		fixture.Daily.WeatherCode = append(fixture.Daily.WeatherCode, pointer(73))
		fixture.Daily.TemperatureMin = append(fixture.Daily.TemperatureMin, pointer(-5.0))
		fixture.Daily.TemperatureMax = append(fixture.Daily.TemperatureMax, pointer(3.2))
		fixture.Daily.Snowfall = append(fixture.Daily.Snowfall, pointer(8.4))
		fixture.Daily.PrecipitationProbability = append(fixture.Daily.PrecipitationProbability, pointer(90.0))
		fixture.Daily.WindGust = append(fixture.Daily.WindGust, pointer(12.3))
	}
	// Partial provider data must preserve zero values and nulls independently.
	fixture.Daily.WeatherCode[1] = nil
	fixture.Daily.TemperatureMin[1] = nil
	fixture.Daily.Snowfall[1] = pointer(0.0)
	fixture.Daily.PrecipitationProbability[1] = nil
	return fixture
}

func TestUnitWeatherParse(t *testing.T) {
	valid := weatherFixture(testNow)
	body, _ := json.Marshal(valid)
	forecast, err := parseWeather(body, testNow)
	days := forecast.Days
	if err != nil || len(days) != 7 || days[0].Date != "2026-12-22" || *days[0].SnowfallCM != 8.4 || days[1].WeatherCode != nil || days[1].TemperatureMinC != nil || *days[1].SnowfallCM != 0 || days[1].PrecipitationProbabilityPercent != nil {
		t.Fatalf("forecast values: %+v, error: %v", days, err)
	}
	if forecast.Current == nil || *forecast.Current.TemperatureC != -2.5 || forecast.Current.WindGustMS != nil ||
		len(forecast.Hours) != weatherDayCount*weatherHourCount || *forecast.Hours[3].SnowfallCM != 0 || forecast.Hours[4].PrecipitationProbabilityPercent != nil {
		t.Fatal("current or hourly fixture values were not preserved")
	}
	for name, mutate := range map[string]func(*openMeteoResponse){
		"timezone":              func(v *openMeteoResponse) { v.Timezone = "UTC" },
		"offset":                func(v *openMeteoResponse) { v.UTCOffset = 0 },
		"unit":                  func(v *openMeteoResponse) { v.Units["snowfall_sum"] = "mm" },
		"missing unit":          func(v *openMeteoResponse) { delete(v.Units, "wind_gusts_10m_max") },
		"short series":          func(v *openMeteoResponse) { v.Daily.WeatherCode = v.Daily.WeatherCode[:6] },
		"missing series":        func(v *openMeteoResponse) { v.Daily.TemperatureMax = nil },
		"invalid date":          func(v *openMeteoResponse) { v.Daily.Dates[0] = "2026-12-32" },
		"duplicate date":        func(v *openMeteoResponse) { v.Daily.Dates[1] = v.Daily.Dates[0] },
		"past date":             func(v *openMeteoResponse) { v.Daily.Dates[0] = "2026-12-21" },
		"temperature range":     func(v *openMeteoResponse) { v.Daily.TemperatureMin[0] = pointer(-101.0) },
		"reversed temperatures": func(v *openMeteoResponse) { v.Daily.TemperatureMin[0] = pointer(4.0) },
		"negative snow":         func(v *openMeteoResponse) { v.Daily.Snowfall[0] = pointer(-0.1) },
		"overfull probability":  func(v *openMeteoResponse) { v.Daily.PrecipitationProbability[0] = pointer(101.0) },
		"negative probability":  func(v *openMeteoResponse) { v.Daily.PrecipitationProbability[0] = pointer(-1.0) },
		"negative gust":         func(v *openMeteoResponse) { v.Daily.WindGust[0] = pointer(-0.1) },
		"invalid code":          func(v *openMeteoResponse) { v.Daily.WeatherCode[0] = pointer(100) },
		"current unit":          func(v *openMeteoResponse) { v.CurrentUnits["wind_speed_10m"] = "km/h" },
		"current time":          func(v *openMeteoResponse) { v.Current.Time = "2026-12-20T00:00" },
		"current wind":          func(v *openMeteoResponse) { v.Current.WindSpeed = pointer(-1.0) },
		"hourly unit":           func(v *openMeteoResponse) { v.HourlyUnits["snowfall"] = "mm" },
		"missing hour":          func(v *openMeteoResponse) { v.Hourly.Temperature = v.Hourly.Temperature[1:] },
		"duplicate hour":        func(v *openMeteoResponse) { v.Hourly.Times[2] = v.Hourly.Times[1] },
		"hourly snowfall":       func(v *openMeteoResponse) { v.Hourly.Snowfall[2] = pointer(-1.0) },
		"hourly probability":    func(v *openMeteoResponse) { v.Hourly.PrecipitationProbability[2] = pointer(101.0) },
		"missing values": func(v *openMeteoResponse) {
			v.Daily.WeatherCode = make([]*int, weatherDayCount)
			v.Daily.TemperatureMin = make([]*float64, weatherDayCount)
			v.Daily.TemperatureMax = make([]*float64, weatherDayCount)
			v.Daily.Snowfall = make([]*float64, weatherDayCount)
			v.Daily.PrecipitationProbability = make([]*float64, weatherDayCount)
			v.Daily.WindGust = make([]*float64, weatherDayCount)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := weatherFixture(testNow)
			mutate(&fixture)
			body, _ := json.Marshal(fixture)
			if _, err := parseWeather(body, testNow); err == nil {
				t.Fatal("invalid provider response accepted")
			}
		})
	}
	if _, err := parseWeather([]byte("{"), testNow); err == nil {
		t.Fatal("malformed JSON accepted")
	}
	// Inclusive physical and percentage bounds, and partial min/max values.
	day := WeatherDay{WeatherCode: pointer(0), TemperatureMinC: pointer(-100.0), TemperatureMaxC: pointer(100.0), SnowfallCM: pointer(0.0), PrecipitationProbabilityPercent: pointer(100.0), WindGustMaxMS: pointer(0.0)}
	if !validWeatherDay(day) || !validWeatherDay(WeatherDay{TemperatureMinC: pointer(0.0)}) || !validWeatherDay(WeatherDay{TemperatureMaxC: pointer(0.0)}) {
		t.Fatal("valid bounds or nulls rejected")
	}
}

func weatherAt(t *testing.T, send exchange, status string, dayCount int) WeatherForecast {
	t.Helper()
	body, header := expect(t, send, "GET", "/api/v1/weather", "", "", "", http.StatusOK)
	if header.Get("Cache-Control") != "no-store" || header.Get("Access-Control-Allow-Origin") != "https://yukimiru.iy0306.com" {
		t.Fatal(header)
	}
	var result WeatherForecast
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	if result.Status != status || len(result.Days) != dayCount || result.Location != weatherLocation || result.Provider != weatherProvider || result.SourceURL != weatherSourceURL {
		t.Fatalf("unexpected weather response: %s", body)
	}
	if (result.FetchedAt == nil) != (status == "unavailable") || result.Days == nil {
		t.Fatalf("invalid forecast timestamp/days: %s", body)
	}
	if status == "unavailable" {
		if result.Current != nil || result.Hours == nil || len(result.Hours) != 0 || result.LaterHours == nil || len(result.LaterHours) != 0 {
			t.Fatal("unavailable response includes weather values")
		}
	} else if result.Current == nil || len(result.Hours) != weatherHourCount || len(result.LaterHours) == 0 {
		t.Fatal("missing current or hourly weather")
	}
	if len(result.LaterHours) > 0 {
		if !result.LaterHours[0].Time.Equal(result.Hours[len(result.Hours)-1].Time.Add(time.Hour)) {
			t.Fatal("forecast is not continuous across the near and later hourly windows")
		}
		for i := 1; i < len(result.LaterHours); i++ {
			if !result.LaterHours[i].Time.Equal(result.LaterHours[i-1].Time.Add(time.Hour)) {
				t.Fatal("later forecast is not continuous")
			}
		}
	}
	return result
}

// This contract serves a deterministic provider fixture over actual TCP and
// exercises the public handler while clocks, provider failures and recovery
// are controlled locally for every suite.
func weatherContract(t *testing.T, server Server, useTCP bool) {
	t.Helper()
	var calls atomic.Int32
	var unavailable atomic.Bool
	var providerNow atomic.Int64
	providerNow.Store(testNow.Unix())
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if q.Get("latitude") != "37.45" || q.Get("longitude") != "138.85" || q.Get("timezone") != "Asia/Tokyo" || q.Get("forecast_days") != "7" || q.Get("wind_speed_unit") != "ms" || q.Get("temperature_unit") != "celsius" || !strings.Contains(q.Get("daily"), "snowfall_sum") || !strings.Contains(q.Get("hourly"), "snowfall") || !strings.Contains(q.Get("current"), "temperature_2m") {
			t.Error("invalid request to forecast provider", r.URL)
		}
		if unavailable.Load() {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(weatherFixture(time.Unix(providerNow.Load(), 0)))
	}))
	defer provider.Close()
	var clock atomic.Int64
	clock.Store(testNow.Unix())
	server.Now = func() time.Time { return time.Unix(clock.Load(), 0) }
	server.Weather = NewWeatherService()
	server.Weather.endpoint = provider.URL
	handler := server.Handler()
	send := recorderExchange(handler)
	if useTCP {
		api := httptest.NewServer(handler)
		defer api.Close()
		send = func(req *http.Request) (*http.Response, error) {
			req.URL.Scheme = "http"
			req.URL.Host = strings.TrimPrefix(api.URL, "http://")
			return api.Client().Do(req)
		}
	}
	unavailable.Store(true)
	weatherAt(t, send, "unavailable", 0)
	weatherAt(t, send, "unavailable", 0)
	if calls.Load() != 1 {
		t.Fatal("upstream errors should be throttled")
	}
	unavailable.Store(false)
	clock.Add(int64(weatherRetryAfter / time.Second))
	fresh := weatherAt(t, send, "fresh", 7)
	if !fresh.FetchedAt.Equal(server.Now()) || fresh.Days[0].Date != "2026-12-22" || *fresh.Days[0].WeatherCode != 73 || *fresh.Days[0].SnowfallCM != 8.4 || *fresh.Days[1].SnowfallCM != 0 || fresh.Days[1].WeatherCode != nil {
		t.Fatal("fixture forecast values were not preserved")
	}
	if !fresh.Hours[0].Time.Equal(testNow.Add(time.Hour)) || !fresh.Hours[23].Time.Equal(testNow.Add(24*time.Hour)) {
		t.Fatal("hours do not start at the current time period")
	}
	if !fresh.LaterHours[0].Time.Equal(testNow.Add(25*time.Hour)) ||
		fresh.LaterHours[len(fresh.LaterHours)-1].Time.Format(weatherDateTime) != "2026-12-28T23:00" {
		t.Fatal("later forecast does not cover the remaining days")
	}
	weatherAt(t, send, "fresh", 7)
	if calls.Load() != 2 {
		t.Fatal("fresh forecast not cached")
	}
	clock.Add(int64(weatherFreshFor / time.Second))
	unavailable.Store(true)
	stale := weatherAt(t, send, "stale", 7)
	if !stale.FetchedAt.Equal(*fresh.FetchedAt) {
		t.Fatal("cache failure changed forecast acquisition time")
	}
	weatherAt(t, send, "stale", 7)
	if calls.Load() != 3 {
		t.Fatal("stale forecast retry not throttled")
	}
	// Advance across local midnight while keeping the previous download within
	// the allowed stale window. Yesterday's day must never appear as a forecast.
	clock.Store(testNow.Add(23 * time.Hour).Unix())
	stale = weatherAt(t, send, "stale", 6)
	if stale.Days[0].Date != "2026-12-23" {
		t.Fatal("past day was retained after rollover")
	}
	if !stale.Hours[0].Time.Equal(server.Now().Add(time.Hour)) || !stale.Hours[23].Time.Equal(server.Now().Add(24*time.Hour)) {
		t.Fatal("stale forecast hours were not advanced")
	}
	if !stale.LaterHours[0].Time.Equal(server.Now().Add(25*time.Hour)) ||
		len(stale.LaterHours) != len(fresh.LaterHours)-23 {
		t.Fatal("later forecast did not advance with the cache window")
	}
	clock.Store(testNow.Add(26 * time.Hour).Unix())
	weatherAt(t, send, "unavailable", 0)
	// Weather failures do not disrupt the independent sensor dashboard.
	dashboardFor(t, send, "test-weather", SourceMeasured)
	clock.Add(int64(weatherRetryAfter / time.Second))
	providerNow.Store(clock.Load())
	unavailable.Store(false)
	recovered := weatherAt(t, send, "fresh", 7)
	if recovered.Days[0].Date != "2026-12-23" || !recovered.FetchedAt.Equal(server.Now()) {
		t.Fatal("provider recovery was not reflected")
	}
}

func TestUnitWeatherContract(t *testing.T) {
	server := apiServer(&memoryStore{samples: map[string]Sample{}}, nil)
	weatherAt(t, recorderExchange(server.Handler()), "unavailable", 0)
	weatherContract(t, server, false)
}

func TestIntegrationWeatherContract(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "integration" {
		t.Skip("run make test-integration")
	}
	store, cache, _ := realStore(t)
	weatherContract(t, apiServer(store, cache), false)
}

func TestE2EWeatherContract(t *testing.T) {
	if os.Getenv("YUKIMIRU_TEST_SUITE") != "e2e" {
		t.Skip("run make test-e2e")
	}
	store, cache, _ := realStore(t)
	weatherContract(t, apiServer(store, cache), true)
}

func TestUnitWeatherConcurrentFetch(t *testing.T) {
	var count atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count.Add(1)
		_ = json.NewEncoder(w).Encode(weatherFixture(testNow))
	}))
	defer provider.Close()
	service := NewWeatherService()
	service.endpoint = provider.URL
	var concurrent sync.WaitGroup
	for range 20 {
		concurrent.Go(func() {
			if got := service.get(t.Context(), testNow); got.Status != "fresh" {
				t.Error(got.Status)
			}
		})
	}
	concurrent.Wait()
	if count.Load() != 1 {
		t.Fatalf("simultaneous visitors caused %d provider calls", count.Load())
	}
}

func TestUnitWeatherFetchFailure(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"oversized": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Repeat("a", weatherBodyLimit+1))
		},
		"malformed":  func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "not JSON") },
		"incomplete": func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{}") },
		"timeout":    func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			provider := httptest.NewServer(handler)
			defer provider.Close()
			service := NewWeatherService()
			service.endpoint = provider.URL
			service.client.Timeout = 50 * time.Millisecond
			if got := service.get(context.Background(), testNow); got.Status != "unavailable" {
				t.Fatal(got.Status)
			}
		})
	}
}

func TestUnitWeatherRefreshDoesNotBlockCachedVisitors(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			close(started)
			<-release
		}
		_ = json.NewEncoder(w).Encode(weatherFixture(testNow))
	}))
	defer provider.Close()
	service := NewWeatherService()
	service.endpoint = provider.URL
	first := service.get(t.Context(), testNow)
	if first.Status != "fresh" {
		t.Fatal(first.Status)
	}
	now := testNow.Add(weatherFreshFor)
	refreshed := make(chan WeatherForecast, 1)
	go func() { refreshed <- service.get(t.Context(), now) }()
	<-started
	cached := make(chan WeatherForecast, 1)
	go func() { cached <- service.get(t.Context(), now) }()
	select {
	case result := <-cached:
		if result.Status != "stale" || !result.FetchedAt.Equal(*first.FetchedAt) {
			close(release)
			t.Fatalf("expected usable stale forecast: %+v", result)
		}
	case <-time.After(time.Second):
		close(release)
		t.Fatal("cached reader blocked behind provider refresh")
	}
	close(release)
	if result := <-refreshed; result.Status != "fresh" || calls.Load() != 2 {
		t.Fatalf("refresh returned %s, provider calls %d", result.Status, calls.Load())
	}
}
