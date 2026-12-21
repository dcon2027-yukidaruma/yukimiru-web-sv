package cloudflare

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

type latestProbe struct {
	*fakeR2
	limits []int32
	gets   atomic.Int32
}

func (p *latestProbe) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	p.limits = append(p.limits, aws.ToInt32(in.MaxKeys))
	return p.fakeR2.ListObjectsV2(ctx, in, opts...)
}

func (p *latestProbe) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	p.gets.Add(1)
	return p.fakeR2.GetObject(ctx, in, opts...)
}

func TestR2LatestDashboard(t *testing.T) {
	now := time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		count int
		age   time.Duration
	}{
		{"empty", 0, 0},
		{"one stale observation", 1, 11 * time.Minute},
		{"delayed older observation", 2, 0},
		{"over history limit", historyLimit + 1, 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, fake := newFakeStore()
			// The newest observation arrives first. All subsequent readings lack AM2302.
			for i := range tc.count {
				sample := reading(now.Add(-tc.age-time.Duration(i)*time.Minute), api.SourceSimulation)
				if i == 0 {
					sample.Readings["am2302"] = api.Reading{Status: "ok", Values: map[string]any{"temperature_c": -2, "humidity_percent": 70}}
				}
				if err := writer.Save(t.Context(), sample); err != nil {
					t.Fatal(err)
				}
			}
			dashboard := func(store *R2Store, query string) api.Dashboard {
				t.Helper()
				server := api.Server{Store: store, Now: func() time.Time { return now }}
				w := httptest.NewRecorder()
				server.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/dashboard"+query, nil))
				var result api.Dashboard
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
					t.Fatalf("dashboard returned %d: %s", w.Code, w.Body)
				}
				return result
			}
			full := dashboard(writer, "")
			if len(full.History) != min(tc.count, historyLimit) {
				t.Fatalf("unexpected history length: %d", len(full.History))
			}
			// Use a cold cache so that a full history read cannot go unnoticed.
			reader, _ := newFakeStore()
			probe := &latestProbe{fakeR2: fake}
			reader.client = probe
			got := dashboard(reader, "?history=0")
			if !reflect.DeepEqual(probe.limits, []int32{1}) || int(probe.gets.Load()) != min(tc.count, 1) {
				t.Fatalf("LIST limits %v, GET count %d", probe.limits, probe.gets.Load())
			}
			full.History = []api.Sample{}
			if !reflect.DeepEqual(got, full) {
				t.Fatal("latest dashboard differs from full dashboard with history removed")
			}
		})
	}
}
