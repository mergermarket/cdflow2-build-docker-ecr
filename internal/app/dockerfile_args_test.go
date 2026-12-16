package app_test

import (
	"os"
	"reflect"
	"testing"

	"github.com/mergermarket/cdflow-release-docker-ecr/internal/app"
)

// inDirectory runs the test with dir as the working directory, as the plugin does when cdflow2 runs it.
func inDirectory(t *testing.T, dir string) {
	t.Helper()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })
}

func runWithDockerfile(t *testing.T, dockerfile string) []called {
	t.Helper()
	inDirectory(t, t.TempDir())
	writeFile(t, ".", "Dockerfile", dockerfile)

	runner := &mockCommandRunner{}
	app.Run(&mockECRClient{}, runner, map[string]interface{}{}, "test-repository", "test-build-id", "test-version")
	return runner.commands
}

func buildAndPush() []called {
	return []called{
		{command: "docker", args: []string{"build", "-f", "Dockerfile", "-t", "test-repository:test-build-id-test-version", "."}},
		{command: "docker", args: []string{"push", "test-repository:test-build-id-test-version"}},
	}
}

var ecrLogin = called{command: "docker", args: []string{"login", "-u", "test-username", "--password-stdin", "test-repository"}, input: "test-password"}

func TestRunLogsInToTheRegistryOfAFromThatUsesAnARG(t *testing.T) {
	// Given: the Dockerfile from ads-service, where the tag comes from an ARG
	t.Setenv("CDFLOW2_DOCKER_AUTH_REGISTRY_OS_WIZ_IO_USERNAME", "wiz-user")
	t.Setenv("CDFLOW2_DOCKER_AUTH_REGISTRY_OS_WIZ_IO_PASSWORD", "wiz-pass")

	// When
	commands := runWithDockerfile(t, `# syntax=docker/dockerfile:1
ARG NODE_VERSION=26.14.0

FROM registry.os.wiz.io/node:${NODE_VERSION}-r0@sha256:01efebfac2cd9206376087f24c1cf0e3ff7facac7b866a92f2cf3d2867c145c0 AS base
FROM base AS test
FROM registry.os.wiz.io/node:${NODE_VERSION}-r0-hardened@sha256:1c0908151cd258d4d0b69c284a40e3b292b943b466e13d53e7d89853c00854b2 AS production
`)

	// Then: logged in to the Wiz registry, once, before the build
	want := append([]called{
		ecrLogin,
		{command: "docker", args: []string{"login", "-u", "wiz-user", "--password-stdin", "registry.os.wiz.io"}, input: "wiz-pass"},
	}, buildAndPush()...)
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("unexpected commands:\n got %v\nwant %v", commands, want)
	}
}

func TestRunLogsInToTheRegistryOfAFromWhereTheRegistryIsAnARG(t *testing.T) {
	t.Setenv("CDFLOW2_DOCKER_AUTH_REGISTRY_OS_WIZ_IO_USERNAME", "wiz-user")
	t.Setenv("CDFLOW2_DOCKER_AUTH_REGISTRY_OS_WIZ_IO_PASSWORD", "wiz-pass")

	commands := runWithDockerfile(t, "ARG REGISTRY=registry.os.wiz.io\nFROM ${REGISTRY}/node:26.14.0-r0\n")

	want := append([]called{
		ecrLogin,
		{command: "docker", args: []string{"login", "-u", "wiz-user", "--password-stdin", "registry.os.wiz.io"}, input: "wiz-pass"},
	}, buildAndPush()...)
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("unexpected commands:\n got %v\nwant %v", commands, want)
	}
}

func TestRunFallsBackToTheWrittenRegistryWhenAnARGHasNoDefault(t *testing.T) {
	// The tag cannot be expanded, but the registry is written out, so its credentials are still found.
	t.Setenv("CDFLOW2_DOCKER_AUTH_REGISTRY_OS_WIZ_IO_USERNAME", "wiz-user")
	t.Setenv("CDFLOW2_DOCKER_AUTH_REGISTRY_OS_WIZ_IO_PASSWORD", "wiz-pass")

	commands := runWithDockerfile(t, "ARG NODE_VERSION\nFROM registry.os.wiz.io/node:${NODE_VERSION}\n")

	want := append([]called{
		ecrLogin,
		{command: "docker", args: []string{"login", "-u", "wiz-user", "--password-stdin", "registry.os.wiz.io"}, input: "wiz-pass"},
	}, buildAndPush()...)
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("unexpected commands:\n got %v\nwant %v", commands, want)
	}
}

func TestRunDoesNotLogInTwiceToTheSameRegistry(t *testing.T) {
	t.Setenv("CDFLOW2_DOCKER_AUTH_INDEX_DOCKER_IO_USERNAME", "hub-user")
	t.Setenv("CDFLOW2_DOCKER_AUTH_INDEX_DOCKER_IO_PASSWORD", "hub-pass")

	commands := runWithDockerfile(t, "ARG V=20\nFROM node:${V} AS a\nFROM node:22 AS b\nFROM alpine\n")

	want := append([]called{
		ecrLogin,
		{command: "docker", args: []string{"login", "-u", "hub-user", "--password-stdin", "index.docker.io"}, input: "hub-pass"},
	}, buildAndPush()...)
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("unexpected commands:\n got %v\nwant %v", commands, want)
	}
}

func TestRunWithoutCredentialsDoesNotLogIn(t *testing.T) {
	commands := runWithDockerfile(t, "ARG V=20\nFROM node:${V}\n")

	want := append([]called{ecrLogin}, buildAndPush()...)
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("unexpected commands:\n got %v\nwant %v", commands, want)
	}
}
