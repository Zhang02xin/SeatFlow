package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const mysqlImage = "mysql:8.4"

func run(ctx context.Context, cfg options) (runErr error) {
	build, err := os.MkdirTemp("", "seatflow-load-build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(build)
	env := append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if _, err := command(ctx, env, "go", "build", "-o", build+"/", "./cmd/server", "./tests/load"); err != nil {
		return err
	}

	name := "seatflow-load-" + strings.ToLower(rand.Text())
	adminPassword, appPassword := rand.Text(), rand.Text()
	env = append(os.Environ(), "MYSQL_ROOT_PASSWORD="+adminPassword, "MYSQL_PASSWORD="+appPassword)
	network, err := command(ctx, nil, "docker", "network", "create", "--internal", name)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, cleanupDocker("network", "rm", network)) }()
	database, err := command(ctx, env, "docker", "run", "--detach", "--rm", "--name", name+"-db", "--network", network, "--network-alias", "mysql",
		"--env", "MYSQL_ROOT_PASSWORD", "--env", "MYSQL_ROOT_HOST=%", "--env", "MYSQL_DATABASE=seatflow_load",
		"--env", "MYSQL_USER=seatflow_load", "--env", "MYSQL_PASSWORD", mysqlImage)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, cleanupDocker("stop", database)) }()
	if cfg.Redis || cfg.Notifications {
		infraEnv := append(env, "REDIS_PORT=0")
		compose := []string{"compose", "-p", name, "-f", "deployments/compose.yaml", "--profile", "cache", "--profile", "events"}
		var services []string
		if cfg.Redis {
			services = append(services, "redis")
		}
		if cfg.Notifications {
			services = append(services, "kafka")
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return err
			}
			infraEnv = append(infraEnv, "KAFKA_PORT="+strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
			if err := listener.Close(); err != nil {
				return err
			}
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			// 项目名称为本轮随机生成，数据卷属于隔离压测。
			_, err := command(cleanup, infraEnv, "docker", append(compose, "down", "--volumes")...)
			runErr = errors.Join(runErr, err)
		}()
		if _, err := command(ctx, infraEnv, "docker", append(append(compose, "up", "-d", "--wait"), services...)...); err != nil {
			return err
		}
		for _, service := range services {
			id, err := command(ctx, infraEnv, "docker", append(compose, "ps", "-q", service)...)
			if err != nil {
				return err
			}
			if _, err := command(ctx, nil, "docker", "network", "connect", "--alias", service, network, id); err != nil {
				return err
			}
		}
	}
	args := []string{"create", "--name", name + "-client", "--network", network, "--env", "SEATFLOW_LOAD_CHILD=1",
		"--env", "MYSQL_ROOT_PASSWORD", "--env", "MYSQL_PASSWORD", "--entrypoint", "/load", mysqlImage}
	client, err := command(ctx, env, "docker", append(args, os.Args[1:]...)...)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, cleanupDocker("rm", "-fv", client)) }()
	for _, name := range []string{"load", "server"} {
		if _, err := command(ctx, nil, "docker", "cp", filepath.Join(build, name), client+":/"+name); err != nil {
			return err
		}
	}
	docker, _ := command(ctx, nil, "docker", "info", "--format", "{{.ServerVersion}} {{.NCPU}} {{.MemTotal}}")
	image, _ := command(ctx, nil, "docker", "image", "inspect", mysqlImage, "--format", "{{json .RepoDigests}}")
	cpu := watchCPU(ctx, database)
	defer cpu.stop()
	cmd := exec.CommandContext(ctx, "docker", "start", "--attach", client)
	cmd.Stderr = os.Stderr
	output, appErr := cmd.Output()
	var report suiteReport
	if err := json.Unmarshal(output, &report); err != nil {
		return errors.Join(appErr, fmt.Errorf("没有收到压测 JSON: %w", err))
	}
	report.Environment["docker_version_cpus_bytes"] = docker
	report.Environment["image_digest"] = image
	report.Environment["host_os"] = runtime.GOOS
	report.Environment["host_arch"] = runtime.GOARCH
	for i := range report.Phases {
		p := &report.Phases[i]
		cpu.collect(p, p.StartedAt, p.EndedAt)
	}
	return errors.Join(appErr, writeReport(&report))
}

func cleanupDocker(args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := command(ctx, nil, "docker", args...)
	return err
}
