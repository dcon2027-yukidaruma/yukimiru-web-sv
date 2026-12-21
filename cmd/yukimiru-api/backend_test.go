package main

import "testing"

func TestReadingsBackend(t *testing.T) {
	settings := []string{"R2_ENDPOINT", "R2_BUCKET", "R2_ACCESS_KEY_ID", "R2_SECRET_ACCESS_KEY"}
	for _, tc := range []struct {
		name, backend string
		fields        int
		wantR2        bool
		wantErr       bool
	}{
		{"development", "", 0, false, false},
		{"explicit MariaDB", "mariadb", 0, false, false},
		{"legacy R2", "", 4, true, false},
		{"explicit R2", "r2", 4, true, false},
		{"lost R2 config", "r2", 0, false, true},
		{"partial R2 config", "r2", 3, false, true},
		{"legacy partial config", "", 1, false, true},
		{"conflicting config", "mariadb", 4, false, true},
		{"unknown backend", "other", 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("READINGS_BACKEND", tc.backend)
			for i, key := range settings {
				value := ""
				if i < tc.fields {
					value = "example"
				}
				t.Setenv(key, value)
			}
			store, err := configuredR2()
			if (err != nil) != tc.wantErr || (store != nil) != tc.wantR2 {
				t.Fatalf("configuredR2() selected R2 = %t, err = %v", store != nil, err)
			}
		})
	}
}
