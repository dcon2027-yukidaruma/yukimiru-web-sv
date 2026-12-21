package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/api"
)

type RestoreCount struct {
	DeviceID string `json:"device_id"`
	Source   string `json:"source"`
	Rows     int    `json:"rows"`
}

// RestoreReadings scans the entire bucket, including records outside the
// dashboard window. MariaStore.Save checks equal retries and rejects a
// different observation at an existing primary key without overwriting it.
func RestoreReadings(ctx context.Context, source *R2Store, target interface {
	Save(context.Context, api.Sample) error
}) (map[string]RestoreCount, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	counts := make(map[string]RestoreCount)
	var mutex sync.Mutex
	var workers sync.WaitGroup
	jobs := make(chan string)
	for range 8 {
		workers.Go(func() {
			for key := range jobs {
				body, err := source.fetch(ctx, key)
				var sample api.Sample
				if err == nil {
					err = json.Unmarshal(body, &sample)
				}
				if err == nil && (api.ValidateSelection(sample.DeviceID, sample.Source) != nil || sample.Readings == nil || sample.ObservedAt.Year() < 2000 || objectKey(sample) != key) {
					err = errors.New("invalid R2 sample identity")
				}
				if err == nil {
					sample.ObservedAt = sample.ObservedAt.UTC().Truncate(time.Microsecond)
					err = target.Save(ctx, sample)
				}
				if err != nil {
					cancel(err)
					return
				}
				mutex.Lock()
				group := prefix(sample.DeviceID, sample.Source)
				count := counts[group]
				count.DeviceID, count.Source = sample.DeviceID, sample.Source
				count.Rows++
				counts[group] = count
				mutex.Unlock()
			}
		})
	}
	input := &s3.ListObjectsV2Input{Bucket: aws.String(source.bucket), Prefix: aws.String("readings/v1/"), MaxKeys: aws.Int32(1000)}
	last := ""
scan:
	for ctx.Err() == nil {
		page, err := source.list(ctx, input)
		if err != nil {
			cancel(err)
			break
		}
		for _, object := range page.Contents {
			key := aws.ToString(object.Key)
			if key <= last {
				cancel(errors.New("R2 listing did not advance"))
				break scan
			}
			last = key
			select {
			case jobs <- key:
			case <-ctx.Done():
				break scan
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			break
		}
		if len(page.Contents) == 0 || page.NextContinuationToken == nil || aws.ToString(page.NextContinuationToken) == aws.ToString(input.ContinuationToken) {
			cancel(errors.New("R2 restore listing has no advancing continuation"))
			break
		}
		input.ContinuationToken = page.NextContinuationToken
	}
	close(jobs)
	workers.Wait()
	return counts, context.Cause(ctx)
}
