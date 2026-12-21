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
			args = append(args, "--profile", "migration")
		}
		cmd := exec.CommandContext(t.Context(), "docker", append(args, "config", "--format", "json")...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
			"API_IMAGE=test", "INGEST_TOKEN=test", "DB_PASSWORD=test", "DB_ROOT_PASSWORD=test", "REDIS_PASSWORD=test"}
		if recovery {
			cmd.Stdin = bytes.NewReader(overlay)
			cmd.Env = append(cmd.Env, "COMPOSE_PROFILES=tunnel,observability", "REALTIME_SIGNALING_STORE=redis")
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
		api := services["api"]
		if api.Image != "test" || services["traefik"].DependsOn["api"].Condition != "service_healthy" {
			t.Fatal("the proxy must wait for a healthy API")
		}
		if recovery {
			if len(api.DependsOn) != 0 || services["cloudflared"].Image == "" || services["datadog"].Image == "" {
				t.Fatal("the API must start independently and retain the tunnel and observability profiles")
			}
			for _, name := range []string{"mariadb", "redis", "atlas"} {
				if _, enabled := services[name]; enabled {
					t.Fatalf("%s is enabled during R2 recovery", name)
				}
			}
			env := api.Environment
			if env["READINGS_BACKEND"] != "r2" || env["DATABASE_DSN"] != "" || env["REDIS_URL"] != "" || env["REALTIME_SIGNALING_STORE"] != "memory" {
				t.Fatal("recovery must use only R2")
			}
			for _, name := range append(r2, "READINGS_BACKEND") {
				t.Setenv(name, env[name])
			}
			if store, err := configuredR2(); err != nil || store == nil {
				t.Fatalf("expected the API to select R2: %v", err)
			}
		} else if api.DependsOn["mariadb"].Condition != "service_healthy" ||
			services["atlas"].DependsOn["mariadb"].Condition != "service_healthy" || api.Environment["DATABASE_DSN"] == "" {
			t.Fatal("MariaDB and Atlas must retain their health checks and database connection")
		}
	}

	for _, name := range r2 {
		if output, err := render(true, name); err == nil || !bytes.Contains(output, []byte(name)) {
			t.Errorf("expected a configuration error identifying the missing %s", name)
		}
	}
}
