package main

import (
	"testing"

	"github.com/dcon2027-yukidaruma/yukimiru-web-sv/internal/cloudflare"
	"github.com/redis/go-redis/v9"
)

func TestConfigureSignaling(t *testing.T) {
	client := redis.NewClient(&redis.Options{})
	defer client.Close()
	for _, tc := range []struct {
		store   string
		client  *redis.Client
		wantErr bool
	}{
		{"", nil, false},
		{"memory", client, false},
		{"redis", nil, true},
		{"redis", client, false},
		{"unknown", client, true},
	} {
		t.Setenv("REALTIME_SIGNALING_STORE", tc.store)
		err := configureSignaling(cloudflare.NewRealtime("app", "secret"), tc.client)
		if (err != nil) != tc.wantErr {
			t.Errorf("store=%q client=%t: unexpected error %v", tc.store, tc.client != nil, err)
		}
	}
}
