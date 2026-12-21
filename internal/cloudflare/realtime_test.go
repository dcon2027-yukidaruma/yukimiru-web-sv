package cloudflare

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

type fakeSFU func(*http.Request) (*http.Response, error)

func (f fakeSFU) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRealtimeSubscriberSignaling(t *testing.T) {
	rtc := NewRealtime("app", "secret")
	rtc.publisher = "published-session"
	var calls []string
	rtc.client = &http.Client{Transport: fakeSFU(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Fatal("missing SFU auth")
		}
		calls = append(calls, r.Method+" "+r.URL.Path)
		var response string
		switch {
		case strings.HasSuffix(r.URL.Path, "/sessions/new"):
			response = `{"sessionId":"viewer"}`
		case strings.HasSuffix(r.URL.Path, "/datachannels/establish"):
			response = `{"sessionDescription":{"type":"offer","sdp":"sdp"},"dataChannel":{"id":0}}`
		case strings.HasSuffix(r.URL.Path, "/renegotiate"):
			response = `{}`
		case strings.HasSuffix(r.URL.Path, "/datachannels/new"):
			body, _ := io.ReadAll(r.Body)
			for _, expected := range []string{`"location":"remote"`, `"sessionId":"published-session"`, `"dataChannelName":"readings-measured"`, `"waitForAck":true`} {
				if !strings.Contains(string(body), expected) {
					t.Errorf("missing %s in %s", expected, body)
				}
			}
			response = `{"dataChannels":[{"id":5}]}`
		default:
			t.Fatalf("unexpected SFU request: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}
	request := func(operation, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		rtc.ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/realtime/"+operation, strings.NewReader(body)))
		return w
	}
	started := request("session", `{"source":"measured"}`)
	if started.Code != 200 {
		t.Fatal(started.Body.String())
	}
	var session struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(started.Body.Bytes(), &session)
	body := `{"token":"` + session.Token + `"}`
	if status := request("channel", body).Code; status != 400 {
		t.Fatalf("early subscribe: %d", status)
	}
	answer := `{"token":"` + session.Token + `","sessionDescription":{"type":"answer","sdp":"sdp"}}`
	if status := request("answer", answer).Code; status != 200 {
		t.Fatalf("answer: %d", status)
	}
	channel := request("channel", body)
	if channel.Code != 200 || !strings.Contains(channel.Body.String(), `"channelId":5`) {
		t.Fatal(channel.Body.String())
	}
	if status := request("channel", body).Code; status != 400 {
		t.Fatalf("duplicate subscribe: %d", status)
	}
	if len(calls) != 4 {
		t.Fatal(calls)
	}
}

func TestRealtimePublishesSample(t *testing.T) {
	rtc := NewRealtime("app", "secret")
	rtc.publisher = "publisher"
	sample := reading(time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC), api.SourceMeasured)
	rtc.Publish(api.Dashboard{Source: sample.Source, DeviceID: sample.DeviceID, Latest: &sample, History: []api.Sample{sample}})
	update := <-rtc.updates
	var frame api.Dashboard
	if err := json.Unmarshal([]byte(update.message), &frame); err != nil || frame.Latest == nil || len(frame.History) != 0 || frame.Latest.DeviceID != sample.DeviceID {
		t.Fatalf("invalid frame: %s", update.message)
	}
}
