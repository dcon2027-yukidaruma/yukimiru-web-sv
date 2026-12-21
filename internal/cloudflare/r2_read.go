package cloudflare

import (
	"context"
	"errors"
	"io"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type objectRead struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	body    []byte
	err     error
}

func (store *R2Store) get(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	store.mu.Lock()
	if body, ok := store.cache[key]; ok {
		store.mu.Unlock()
		return body, nil
	}
	read := store.pending[key]
	if read == nil {
		if store.pending == nil {
			store.pending = make(map[string]*objectRead)
		}
		// The first caller can leave while other callers still need this object.
		shared, cancel := context.WithCancel(context.WithoutCancel(ctx))
		read = &objectRead{done: make(chan struct{}), cancel: cancel}
		store.pending[key] = read
		go store.load(shared, key, read)
	}
	read.waiters++
	store.mu.Unlock()

	select {
	case <-read.done:
		return read.body, read.err
	case <-ctx.Done():
		store.mu.Lock()
		read.waiters--
		if read.waiters == 0 && store.pending[key] == read {
			delete(store.pending, key)
			read.cancel()
		}
		store.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (store *R2Store) load(ctx context.Context, key string, read *objectRead) {
	defer read.cancel()
	read.body, read.err = store.fetch(ctx, key)
	store.mu.Lock()
	defer store.mu.Unlock()
	// After the last waiter leaves, a retry can already own this key.
	if store.pending[key] == read {
		delete(store.pending, key)
		if read.err == nil {
			store.rememberLocked(key, read.body)
		}
	}
	close(read.done)
}

// Share one budget across all GETs (including body reads) and LISTs. Listings
// are never cached, so a new request can discover newly written objects.
func (store *R2Store) acquireRead(ctx context.Context) error {
	store.mu.Lock()
	if store.readSlots == nil {
		store.readSlots = make(chan struct{}, readConcurrency)
	}
	store.mu.Unlock()
	select {
	case store.readSlots <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-store.readSlots
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (store *R2Store) list(ctx context.Context, input *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	if err := store.acquireRead(ctx); err != nil {
		return nil, err
	}
	defer func() { <-store.readSlots }()
	return store.client.ListObjectsV2(ctx, input)
}

func (store *R2Store) fetch(ctx context.Context, key string) ([]byte, error) {
	if err := store.acquireRead(ctx); err != nil {
		return nil, err
	}
	defer func() { <-store.readSlots }()
	object, err := store.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(store.bucket), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	defer object.Body.Close()
	body, err := io.ReadAll(io.LimitReader(object.Body, (2<<20)+1))
	if len(body) > 2<<20 {
		return nil, errors.New("R2 reading exceeds size limit")
	}
	return body, err
}
