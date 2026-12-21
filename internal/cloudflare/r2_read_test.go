package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

// Stall body reads after GetObject returns to exercise the whole GET lifetime.
type gatedR2 struct {
	*fakeR2
	release chan struct{}
	gets    atomic.Int32
	closed  atomic.Int32
	readErr error
}

func newGatedStore() (*R2Store, *gatedR2) {
	store, fake := newFakeStore()
	client := &gatedR2{fakeR2: fake, release: make(chan struct{})}
	store.client = client
	return store, client
}

func (f *gatedR2) GetObject(ctx context.Context, input *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.gets.Add(1)
	out, err := f.fakeR2.GetObject(ctx, input, opts...)
	if err == nil {
		out.Body = &gatedBody{out.Body, ctx, f}
	}
	return out, err
}

type gatedBody struct {
	io.ReadCloser
	ctx    context.Context
	client *gatedR2
}

func (body *gatedBody) Read(p []byte) (int, error) {
	select {
	case <-body.ctx.Done():
		return 0, body.ctx.Err()
	case <-body.client.release:
		if body.client.readErr != nil {
			return 0, body.client.readErr
		}
		return body.ReadCloser.Read(p)
	}
}

func (body *gatedBody) Close() error {
	body.client.closed.Add(1)
	return body.ReadCloser.Close()
}

func TestR2HistorySharesColdReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, client := newGatedStore()
		start := time.Now()
		addSample := func(offset time.Duration) {
			sample := reading(start.Add(offset), api.SourceMeasured)
			body, err := json.Marshal(sample)
			if err != nil {
				t.Fatal(err)
			}
			client.objects[objectKey(sample)] = body
		}
		addSample(time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		// Cancel both the caller starting the GET and one joining it.
		canceled := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := store.History(ctx, "roof-01", api.SourceMeasured)
				canceled <- err
			}()
			synctest.Wait()
		}
		for range 18 {
			go func() {
				samples, err := store.History(t.Context(), "roof-01", api.SourceMeasured)
				if err != nil || len(samples) != 1 || !samples[0].ObservedAt.Equal(start.Add(time.Second)) {
					t.Errorf("shared read: samples=%v err=%v", samples, err)
				}
			}()
		}
		synctest.Wait()
		cancel()
		synctest.Wait()
		for range 2 {
			select {
			case err := <-canceled:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("canceled caller: %v", err)
				}
			default:
				t.Error("canceled caller still waiting")
			}
		}
		close(client.release)
		synctest.Wait()
		if got := client.gets.Load(); got != 1 {
			t.Fatalf("20 concurrent requests made %d GETs", got)
		}

		// Another writer adds both a new sample and a late observation.
		addSample(2 * time.Second)
		addSample(0)
		samples, err := store.History(t.Context(), "roof-01", api.SourceMeasured)
		if err != nil || len(samples) != 3 || client.gets.Load() != 3 {
			t.Fatalf("refresh: samples=%v err=%v GETs=%d", samples, err, client.gets.Load())
		}
		for i, sample := range samples {
			if !sample.ObservedAt.Equal(start.Add(time.Duration(i) * time.Second)) {
				t.Fatalf("history out of order: %v", samples)
			}
		}
	})
}

func TestR2ReadLimitAcrossKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, client := newGatedStore()
		const total = 2 * readConcurrency
		for i := range total {
			key := strconv.Itoa(i)
			client.objects[key] = []byte(key)
		}
		for key := range client.objects {
			go func() {
				body, err := store.get(t.Context(), key)
				if err != nil || string(body) != key {
					t.Errorf("get %s: body=%q err=%v", key, body, err)
				}
			}()
		}
		synctest.Wait()
		if n := client.gets.Load(); n != readConcurrency {
			t.Errorf("concurrent GETs: %d, want %d", n, readConcurrency)
		}
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			if err := store.Ping(ctx); !errors.Is(err, context.Canceled) {
				t.Errorf("LIST should wait for a slot: %v", err)
			}
		}()
		go func() {
			if _, err := store.get(ctx, "queued"); !errors.Is(err, context.Canceled) {
				t.Errorf("queued GET: %v", err)
			}
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		close(client.release)
		synctest.Wait()
		if client.gets.Load() != total || client.closed.Load() != total {
			t.Fatalf("GETs=%d closed=%d, want %d", client.gets.Load(), client.closed.Load(), total)
		}
	})
}

func TestR2ReadRetryAfterCancellationAndFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, client := newGatedStore()
		client.objects["key"] = []byte("value")
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			if _, err := store.get(ctx, "key"); !errors.Is(err, context.Canceled) {
				t.Errorf("last caller: %v", err)
			}
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if client.closed.Load() != 1 {
			t.Error("GET still running with no waiters")
		}
		if _, err := store.get(ctx, "key"); !errors.Is(err, context.Canceled) {
			t.Errorf("already canceled caller: %v", err)
		}

		client.readErr = errors.New("interrupted body")
		for range 2 {
			go func() {
				if _, err := store.get(t.Context(), "key"); !errors.Is(err, client.readErr) {
					t.Errorf("shared failure: %v", err)
				}
			}()
		}
		synctest.Wait()
		close(client.release)
		synctest.Wait()
		client.readErr = nil
		body, err := store.get(t.Context(), "key")
		if err != nil || string(body) != "value" || client.gets.Load() != 3 || client.closed.Load() != 3 {
			t.Fatalf("retry: body=%q err=%v GETs=%d closed=%d", body, err, client.gets.Load(), client.closed.Load())
		}
	})
}
