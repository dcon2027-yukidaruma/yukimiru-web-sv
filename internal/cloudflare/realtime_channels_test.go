package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

type routedFrame struct{ name, message string }

type recordingChannel struct {
	name   string
	frames *[]routedFrame
}

func (recordingChannel) BufferedAmount() uint64 { return 0 }
func (c recordingChannel) SendText(message string) error {
	*c.frames = append(*c.frames, routedFrame{c.name, message})
	return nil
}

func TestDeviceSubscriptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rtc := NewRealtime("app", "secret")
		var subscribed string
		rtc.client.Transport = fakeSFU(func(r *http.Request) (*http.Response, error) {
			var response string
			switch {
			case strings.HasSuffix(r.URL.Path, "/sessions/new"):
				response = `{"sessionId":"viewer"}`
			case strings.HasSuffix(r.URL.Path, "/datachannels/establish"):
				response = `{"sessionDescription":{"type":"offer","sdp":"sdp"},"dataChannel":{"id":0}}`
			case strings.HasSuffix(r.URL.Path, "/renegotiate"):
				response = `{}`
			case strings.HasSuffix(r.URL.Path, "/datachannels/new"):
				var req struct {
					DataChannels []struct{ Location, SessionID, DataChannelName string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.DataChannels) != 1 {
					t.Fatal("invalid SFU channel request")
				}
				channel := req.DataChannels[0]
				if channel.Location != "remote" || channel.SessionID != rtc.publisher {
					t.Fatalf("wrong publisher: %+v", channel)
				}
				subscribed = channel.DataChannelName
				response = `{"dataChannels":[{"id":5}]}`
			default:
				t.Fatalf("unexpected path %s", r.URL.Path)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
		})
		request := func(operation, body string, status int) string {
			t.Helper()
			w := httptest.NewRecorder()
			rtc.ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/realtime/"+operation, strings.NewReader(body)))
			if w.Code != status {
				t.Fatalf("%s: %d, %s", operation, w.Code, w.Body.String())
			}
			return w.Body.String()
		}
		subscribe := func(body string, status int) string {
			t.Helper()
			var session struct{ Token string }
			if err := json.Unmarshal([]byte(request("session", body, 200)), &session); err != nil {
				t.Fatal(err)
			}
			request("answer", `{"token":"`+session.Token+`","sessionDescription":{"type":"answer","sdp":"sdp"}}`, 200)
			// A later request cannot change the selection bound to this token.
			subscribed = ""
			resp := request("channel", `{"token":"`+session.Token+`","device_id":"other","source":"simulation"}`, status)
			if status == 200 && (subscribed == "" || !strings.Contains(resp, `"channelName":"`+subscribed+`"`)) {
				t.Fatalf("subscriber label mismatch: %s / %s", resp, subscribed)
			}
			return subscribed
		}
		for _, publisher := range []string{"first", "reconnected"} {
			rtc.publisher = publisher
			var frames, expected []routedFrame
			rtc.channels = newPublisherChannels(func(_ context.Context, route string) (realtimeChannel, error) {
				if route == "measured-unavailable" {
					return nil, errors.New("allocation failed")
				}
				return recordingChannel{"readings-" + route, &frames}, nil
			})
			for _, invalid := range []string{
				`{"device_id":"","source":"measured"}`,
				`{"device_id":"a/b","source":"measured"}`,
				`{"device_id":"` + strings.Repeat("a", 65) + `","source":"measured"}`,
				`{"device_id":"roof-02","source":"measured-roof-01"}`,
			} {
				request("session", invalid, 400)
			}
			if subscribe(`{"device_id":"unavailable","source":"measured"}`, 503) != "" {
				t.Fatal("subscribed despite local allocation failure")
			}
			if subscribe(`{"source":"measured"}`, 200) != "readings-measured" {
				t.Fatal("legacy viewer must select roof-01")
			}
			type target struct{ device, source, name string }
			targets := []target{
				{"roof-01", api.SourceMeasured, "readings-measured"},
				{"roof-02", api.SourceMeasured, "readings-measured-roof-02"},
				{"roof-01", api.SourceSimulation, "readings-simulation"},
				{"roof-02", api.SourceSimulation, "readings-simulation-roof-02"},
			}
			for _, v := range targets {
				body := fmt.Sprintf(`{"device_id":%q,"source":%q}`, v.device, v.source)
				if got := subscribe(body, 200); got != v.name {
					t.Fatalf("subscribed to %s, want %s", got, v.name)
				}
			}
			if len(rtc.channels.snapshot()) != len(targets) {
				t.Fatal("unexpected number of channels")
			}
			rtc.Publish(api.Dashboard{DeviceID: "unwatched", Source: api.SourceMeasured})
			if len(rtc.updates) != 0 {
				t.Fatal("queued unwatched device")
			}

			// A queued update for a previous publisher's route has no recipient here.
			rtc.updates <- publication{source: "measured-previous", message: "refresh"}
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			go func() {
				if err := rtc.publishLoop(ctx, nil, rtc.channels); err != nil {
					t.Error(err)
				}
			}()
			for _, v := range targets {
				sample := reading(time.Now(), v.source)
				sample.DeviceID = v.device
				dashboard := api.Dashboard{DeviceID: v.device, Source: v.source, Latest: &sample, History: []api.Sample{}}
				sample.Readings["uart"] = api.Reading{Status: "read_error", Error: "x"}
				body, _ := json.Marshal(dashboard)
				for _, size := range []int{len(body), 16 << 10, (16 << 10) + 1} {
					sample.Readings["uart"] = api.Reading{Status: "read_error", Error: strings.Repeat("x", 1+size-len(body))}
					rtc.Publish(dashboard)
					frame, _ := json.Marshal(dashboard)
					if size > 16<<10 {
						frame = []byte("refresh")
					}
					expected = append(expected, routedFrame{v.name, string(frame)})
				}
			}
			synctest.Wait()
			if !slices.Equal(frames, expected) {
				t.Fatalf("%s: expected one message per device and source, including targeted refresh", publisher)
			}
			cancel()
			synctest.Wait()
		}
	})
}

func TestPublisherChannelsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var opened int
		release := make(chan struct{})
		channels := newPublisherChannels(func(_ context.Context, route string) (realtimeChannel, error) {
			opened++
			if route == "slow" {
				<-release
			}
			return recordingChannel{name: route}, nil
		})
		if err := channels.ensure(t.Context(), "existing"); err != nil {
			t.Fatal(err)
		}
		for range 8 {
			go func() {
				if err := channels.ensure(t.Context(), "slow"); err != nil {
					t.Error(err)
				}
			}()
		}
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := channels.ensure(ctx, "another"); !errors.Is(err, context.Canceled) {
			t.Error("blocked allocation ignored cancellation")
		}
		if channels.get("existing") == nil || len(channels.snapshot()) != 1 {
			t.Error("blocked allocation affected open channels")
		}
		close(release)
		synctest.Wait()
		if opened != 2 {
			t.Fatalf("duplicate allocations: %d", opened)
		}
		for i := 2; i < maxPublisherChannels; i++ {
			if err := channels.ensure(t.Context(), fmt.Sprint(i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := channels.ensure(t.Context(), "overflow"); err == nil || opened != maxPublisherChannels {
			t.Fatal("channel limit bypassed")
		}
		if err := channels.ensure(t.Context(), "existing"); err != nil {
			t.Error("reconnect should reuse channel at capacity")
		}
	})
}
