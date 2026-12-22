package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
)

// Render the actual Compose merge with synthetic settings, without a Docker daemon.
func TestR2RecoveryCompose(t *testing.T) {
	if err := exec.Command("docker", "compose", "version").Run(); err != nil && os.Getenv("CI") == "" {
		t.Skip("Docker Compose is unavailable")
	}
	overlay, err := os.ReadFile("../../deploy/compose.r2.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r2 := []string{"R2_ENDPOINT", "R2_BUCKET", "R2_ACCESS_KEY_ID", "R2_SECRET_ACCESS_KEY"}
	render := func(recovery bool, missing string) ([]byte, error) {
		args := []string{"compose", "--env-file", os.DevNull, "-f", "../../deploy/compose.yaml"}
		if recovery {
			args = append(args, "-f", "-")
		} else {
			args = append(args, "--profile", "migration", "--profile", "green", "--profile", "realtime")
		}
		cmd := exec.CommandContext(t.Context(), "docker", append(args, "config", "--format", "json")...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
			"API_IMAGE=test", "API_SERVICE_MODE=api", "REALTIME_IMAGE=separate-image", "INGEST_TOKEN=test", "DB_PASSWORD=test", "DB_ROOT_PASSWORD=test", "REDIS_PASSWORD=test"}
		if recovery {
			cmd.Stdin = bytes.NewReader(overlay)
			cmd.Env = append(cmd.Env, "COMPOSE_PROFILES=tunnel,observability,green", "REALTIME_SIGNALING_STORE=redis")
			for _, name := range r2 {
				if name != missing {
					cmd.Env = append(cmd.Env, name+"=test")
				}
			}
		}
		data, err := cmd.Output()
		if exit, ok := err.(*exec.ExitError); ok {
			return exit.Stderr, err
		}
		return data, err
	}

	for _, recovery := range []bool{true, false} {
		data, err := render(recovery, "")
		if err != nil {
			t.Fatalf("compose config (recovery=%t): %v, %s", recovery, err, data)
		}
		var project struct {
			Services map[string]struct {
				Image       string
				Environment map[string]string
				DependsOn   map[string]struct{ Condition string } `json:"depends_on"`
			}
		}
		if err := json.Unmarshal(data, &project); err != nil {
			t.Fatal(err)
		}
		services := project.Services
		if len(services["traefik"].DependsOn) != 0 {
			t.Fatal("Traefik must start independently of either API slot")
		}
		for _, slot := range []string{"api", "api-green"} {
			api := services[slot]
			if api.Image != "test" {
				t.Fatalf("%s must use the configured image", slot)
			}
			if recovery {
				if len(api.DependsOn) != 0 {
					t.Fatalf("%s must start independently during R2 recovery", slot)
				}
				env := api.Environment
				if env["READINGS_BACKEND"] != "r2" || env["DATABASE_DSN"] != "" || env["REDIS_URL"] != "" || env["REALTIME_SIGNALING_STORE"] != "memory" || env["YUKIMIRU_SERVICE_MODE"] != "combined" {
					t.Fatalf("%s must use only R2 in recovery", slot)
				}
			} else if api.DependsOn["mariadb"].Condition != "service_healthy" || api.Environment["DATABASE_DSN"] == "" || api.Environment["YUKIMIRU_SERVICE_MODE"] != "api" {
				t.Fatalf("%s must retain its database connection and health check", slot)
			}
		}
		if recovery {
			if services["cloudflared"].Image == "" || services["datadog"].Image == "" {
				t.Fatal("the API must start independently and retain the tunnel and observability profiles")
			}
			for _, name := range []string{"mariadb", "redis", "atlas", "realtime"} {
				if _, enabled := services[name]; enabled {
					t.Fatalf("%s is enabled during R2 recovery", name)
				}
			}
			env := services["api"].Environment
			for _, name := range append(r2, "READINGS_BACKEND") {
				t.Setenv(name, env[name])
			}
			if store, err := configuredR2(); err != nil || store == nil {
				t.Fatalf("expected the API to select R2: %v", err)
			}
		} else {
			if services["atlas"].DependsOn["mariadb"].Condition != "service_healthy" {
				t.Fatal("Atlas must retain the MariaDB health check")
			}
			gateway := services["realtime"]
			if gateway.Image != "separate-image" || gateway.Environment["YUKIMIRU_SERVICE_MODE"] != "realtime" ||
				gateway.Environment["REDIS_URL"] == "" || gateway.Environment["DATABASE_DSN"] != "" ||
				gateway.DependsOn["redis"].Condition != "service_healthy" {
				t.Fatal("realtime must use an independent image and only the Redis dependency")
			}
		}
	}

	for _, name := range r2 {
		if output, err := render(true, name); err == nil || !bytes.Contains(output, []byte(name)) {
			t.Errorf("expected a configuration error identifying the missing %s", name)
		}
	}
}
