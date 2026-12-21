package cloudflare

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

const historyLimit = 1000
const cacheLimit = 16 << 20

type objectClient interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

type R2Store struct {
	client      objectClient
	bucket      string
	mu          sync.Mutex
	cache       map[string][]byte
	cacheBytes  int
	probeMu     sync.Mutex
	lastHealthy time.Time
}

func NewR2Store(endpoint, bucket, accessKey, secretKey string) *R2Store {
	client := s3.New(s3.Options{
		Region: "auto", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials:                credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	return &R2Store{client: client, bucket: bucket, cache: make(map[string][]byte)}
}

func prefix(device, source string) string {
	return "readings/v1/" + source + "/" + base64.RawURLEncoding.EncodeToString([]byte(device)) + "/"
}

func objectKey(sample api.Sample) string {
	// The fixed-width reverse timestamp lets ListObjectsV2 fetch the newest
	// observations first, regardless of the order in which they arrived.
	return fmt.Sprintf("%s%020d.json", prefix(sample.DeviceID, sample.Source), int64(1<<63-1)-sample.ObservedAt.UnixMicro())
}

func (store *R2Store) remember(key string, body []byte) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, ok := store.cache[key]; ok || len(body) > cacheLimit {
		return
	}
	// All objects are immutable. Bound the in-process cache by payload bytes.
	if store.cacheBytes+len(body) > cacheLimit {
		clear(store.cache)
		store.cacheBytes = 0
	}
	store.cache[key] = body
	store.cacheBytes += len(body)
}

func (store *R2Store) get(ctx context.Context, key string) ([]byte, error) {
	store.mu.Lock()
	body := store.cache[key]
	store.mu.Unlock()
	if body != nil {
		return body, nil
	}
	object, err := store.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(store.bucket), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	defer object.Body.Close()
	body, err = io.ReadAll(io.LimitReader(object.Body, (2<<20)+1))
	if len(body) > 2<<20 {
		return nil, errors.New("R2 reading exceeds size limit")
	}
	if err == nil {
		store.remember(key, body)
	}
	return body, err
}

func (store *R2Store) Save(ctx context.Context, sample api.Sample) error {
	body, err := json.Marshal(sample)
	if err != nil {
		return err
	}
	key := objectKey(sample)
	_, err = store.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(store.bucket), Key: aws.String(key), Body: bytes.NewReader(body),
		ContentType: aws.String("application/json"), IfNoneMatch: aws.String("*"),
	})
	if err == nil {
		store.remember(key, body)
		return nil
	}
	var apiError smithy.APIError
	if !errors.As(err, &apiError) || apiError.ErrorCode() != "PreconditionFailed" {
		return err
	}
	previous, err := store.get(ctx, key)
	if err != nil {
		return err
	}
	var existing api.Sample
	if err := json.Unmarshal(previous, &existing); err != nil {
		return err
	}
	normalized, err := json.Marshal(existing)
	if err != nil {
		return err
	}
	if !bytes.Equal(body, normalized) {
		return api.ErrConflict
	}
	return nil
}

func (store *R2Store) History(ctx context.Context, device, source string) ([]api.Sample, error) {
	keys := make([]string, 0, historyLimit)
	input := &s3.ListObjectsV2Input{Bucket: aws.String(store.bucket), Prefix: aws.String(prefix(device, source))}
	for len(keys) < historyLimit {
		input.MaxKeys = aws.Int32(int32(historyLimit - len(keys)))
		page, err := store.client.ListObjectsV2(ctx, input)
		if err != nil {
			return nil, err
		}
		for _, object := range page.Contents {
			keys = append(keys, aws.ToString(object.Key))
		}
		if !aws.ToBool(page.IsTruncated) {
			break
		}
		if page.NextContinuationToken == nil {
			return nil, errors.New("missing R2 continuation token")
		}
		input.ContinuationToken = page.NextContinuationToken
	}
	samples := make([]api.Sample, len(keys))
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var workers sync.WaitGroup
	const concurrency = 16
	for offset := range min(concurrency, len(keys)) {
		workers.Go(func() {
			for index := offset; index < len(keys) && ctx.Err() == nil; index += concurrency {
				body, err := store.get(ctx, keys[index])
				if err == nil {
					err = json.Unmarshal(body, &samples[index])
				}
				if err != nil {
					cancel(err)
					return
				}
				if objectKey(samples[index]) != keys[index] || samples[index].DeviceID != device || samples[index].Source != source {
					cancel(errors.New("invalid R2 sample identity"))
					return
				}
			}
		})
	}
	workers.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	slices.Reverse(samples)
	return samples, nil
}

func (store *R2Store) Ping(ctx context.Context) error {
	store.probeMu.Lock()
	defer store.probeMu.Unlock()
	// A bucket-scoped Object Read & Write token can list objects. Avoid
	// a billable list on every container health check while R2 is healthy.
	if time.Since(store.lastHealthy) < 30*time.Second {
		return nil
	}
	_, err := store.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(store.bucket), Prefix: aws.String("readings/v1/"), MaxKeys: aws.Int32(1),
	})
	if err == nil {
		store.lastHealthy = time.Now()
	}
	return err
}

// MigrateReadings copies every row (including history beyond the dashboard limit).
// A stopped migration can be rerun: equal objects are successful retries and
// conflicting objects stop the migration without overwriting either version.
func MigrateReadings(ctx context.Context, db api.MariaStore, target *R2Store) (int, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	rows, err := db.DB.QueryContext(ctx, "SELECT device_id, source, observed_at, readings FROM readings ORDER BY device_id, source, observed_at")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var count atomic.Int64
	var workers sync.WaitGroup
	jobs := make(chan api.Sample)
	// Independent immutable keys can be copied concurrently. Stop scheduling
	// rows at the first failure and wait for all in-flight writes to finish.
	for range 8 {
		workers.Go(func() {
			for sample := range jobs {
				if err := target.Save(ctx, sample); err != nil {
					cancel(err)
					return
				}
				count.Add(1)
			}
		})
	}
scan:
	for rows.Next() {
		var sample api.Sample
		var readings []byte
		if err := rows.Scan(&sample.DeviceID, &sample.Source, &sample.ObservedAt, &readings); err != nil {
			cancel(err)
			break
		}
		if err := json.Unmarshal(readings, &sample.Readings); err != nil {
			cancel(err)
			break
		}
		sample.ObservedAt = sample.ObservedAt.UTC().Truncate(time.Microsecond)
		select {
		case jobs <- sample:
		case <-ctx.Done():
			break scan
		}
	}
	if err := rows.Err(); err != nil {
		cancel(err)
	}
	close(jobs)
	workers.Wait()
	return int(count.Load()), context.Cause(ctx)
}
