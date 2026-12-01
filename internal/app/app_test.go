package app_test

import (
	"encoding/base64"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ecr"
	"github.com/aws/aws-sdk-go/service/ecr/ecriface"

	"github.com/mergermarket/cdflow-release-docker-ecr/internal/app"
)

type mockECRClient struct {
	ecriface.ECRAPI
}

func (mock *mockECRClient) GetAuthorizationToken(input *ecr.GetAuthorizationTokenInput) (*ecr.GetAuthorizationTokenOutput, error) {
	return &ecr.GetAuthorizationTokenOutput{
		AuthorizationData: []*ecr.AuthorizationData{
			{AuthorizationToken: aws.String(base64.StdEncoding.EncodeToString([]byte("test-username:test-password")))},
		},
	}, nil
}

type called struct {
	command string
	args    []string
	input   string
}

type mockCommandRunner struct {
	app.CommandRunner
	commands []called
	onRun    func(args []string)
}

func (mock *mockCommandRunner) Run(command string, args ...string) {
	mock.commands = append(mock.commands, called{command: command, args: args})
	if mock.onRun != nil {
		mock.onRun(args)
	}
}

func (mock *mockCommandRunner) RunWithInput(input, command string, args ...string) {
	mock.commands = append(mock.commands, called{command: command, args: args, input: input})
}
func (mock *mockCommandRunner) RunWithOutput(command string, args ...string) (string, error) {
	mock.commands = append(mock.commands, called{command: command, args: args})
	return "[[driver-type io.containerd.snapshotter.v1]]", nil // Mocking output as empty for simplicity
}

func TestMain(m *testing.M) {
	// Make tests independent of files that may exist on the machine running them.
	app.SetCACertPath("/nonexistent/ca.pem")
	app.SetBuildkitConfigPath("/nonexistent/buildkitd.toml")
	os.Exit(m.Run())
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRun(t *testing.T) {
	// Given
	ecr := &mockECRClient{}
	commandRunner := &mockCommandRunner{}

	params := map[string]interface{}{}

	// When
	app.Run(ecr, commandRunner, params, "test-repository", "test-build-id", "test-version")

	// Then
	if !reflect.DeepEqual(commandRunner.commands, []called{
		{command: "docker", args: []string{"login", "-u", "test-username", "--password-stdin", "test-repository"}, input: "test-password"},
		{command: "docker", args: []string{"build", "-f", "Dockerfile", "-t", "test-repository:test-build-id-test-version", "."}},
		{command: "docker", args: []string{"push", "test-repository:test-build-id-test-version"}},
	}) {
		log.Fatal("unexpected commands:", commandRunner.commands)
	}

}

func TestRunWithParams(t *testing.T) {
	// Given
	ecr := &mockECRClient{}
	commandRunner := &mockCommandRunner{}

	params := map[string]interface{}{
		"dockerfile": "test1.Dockerfile",
		"context":    "./test",
	}

	// When
	app.Run(ecr, commandRunner, params, "test-repository", "test-build-id", "test-version")

	// Then
	if !reflect.DeepEqual(commandRunner.commands, []called{
		{command: "docker", args: []string{"login", "-u", "test-username", "--password-stdin", "test-repository"}, input: "test-password"},
		{command: "docker", args: []string{"build", "-f", "test1.Dockerfile", "-t", "test-repository:test-build-id-test-version", "./test"}},
		{command: "docker", args: []string{"push", "test-repository:test-build-id-test-version"}},
	}) {
		log.Fatal("unexpected commands:", commandRunner.commands)
	}
}

func TestBuildxRun(t *testing.T) {
	// Given
	ecr := &mockECRClient{}
	commandRunner := &mockCommandRunner{}

	params := map[string]interface{}{
		"buildx":    true,
		"platforms": "linux/arm64,linux/386,linux/s390x",
	}

	// When
	app.Run(ecr, commandRunner, params, "test-repository", "test-build-id", "test-version")

	// Then
	if !reflect.DeepEqual(commandRunner.commands, []called{
		{command: "docker", args: []string{"login", "-u", "test-username", "--password-stdin", "test-repository"}, input: "test-password"},
		{command: "docker", args: []string{"run", "--privileged", "--rm", "tonistiigi/binfmt", "--install", "all"}},
		{command: "docker", args: []string{"buildx", "create", "--bootstrap", "--use", "--name", "container", "--driver", "docker-container"}},
		{command: "docker", args: []string{"info", "-f", "{{.DriverStatus}}"}},
		{command: "docker", args: []string{"buildx", "build", "--push", "--load", "--platform", "linux/arm64,linux/386,linux/s390x", "-f", "Dockerfile", "-t", "test-repository:test-build-id-test-version", "."}},
	}) {
		log.Fatal("unexpected commands:", commandRunner.commands)
	}
}

func TestRunWithCACertAddsBuildSecret(t *testing.T) {
	// Given
	caCert := writeFile(t, t.TempDir(), "ca.pem", "cert")
	defer app.SetCACertPath(caCert)()
	ecr := &mockECRClient{}
	commandRunner := &mockCommandRunner{}

	// When
	app.Run(ecr, commandRunner, map[string]interface{}{"secrets": []interface{}{"id=other,src=/other"}}, "test-repository", "test-build-id", "test-version")

	// Then
	if !reflect.DeepEqual(commandRunner.commands, []called{
		{command: "docker", args: []string{"login", "-u", "test-username", "--password-stdin", "test-repository"}, input: "test-password"},
		{command: "docker", args: []string{"build", "-f", "Dockerfile", "-t", "test-repository:test-build-id-test-version", "--secret", "id=other,src=/other", "--secret", "id=cdflow2-ca,src=" + caCert, "."}},
		{command: "docker", args: []string{"push", "test-repository:test-build-id-test-version"}},
	}) {
		log.Fatal("unexpected commands:", commandRunner.commands)
	}
}

func TestRunWithCACertDoesNotOverrideUserSecret(t *testing.T) {
	// Given
	caCert := writeFile(t, t.TempDir(), "ca.pem", "cert")
	defer app.SetCACertPath(caCert)()
	ecr := &mockECRClient{}
	commandRunner := &mockCommandRunner{}

	// When
	app.Run(ecr, commandRunner, map[string]interface{}{"secrets": []interface{}{"id=cdflow2-ca,src=/mine.pem"}}, "test-repository", "test-build-id", "test-version")

	// Then
	if !reflect.DeepEqual(commandRunner.commands[1].args, []string{"build", "-f", "Dockerfile", "-t", "test-repository:test-build-id-test-version", "--secret", "id=cdflow2-ca,src=/mine.pem", "."}) {
		log.Fatal("unexpected commands:", commandRunner.commands)
	}
}

func TestBuildxRunWithCACertGeneratesBuildkitConfig(t *testing.T) {
	// Given
	dir := t.TempDir()
	caCert := writeFile(t, dir, "ca.pem", "cert")
	defer app.SetCACertPath(caCert)()
	writeFile(t, dir, "Dockerfile", "FROM python:3.8\nFROM --platform=linux/amd64 ghcr.io/org/base:1 AS base\nFROM scratch\nFROM base\n")
	previousDir, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(previousDir)

	var configPath, configContent string
	commandRunner := &mockCommandRunner{onRun: func(args []string) {
		for i, arg := range args {
			if arg == "--buildkitd-config" && configPath == "" {
				configPath = args[i+1]
				content, err := os.ReadFile(configPath)
				if err != nil {
					t.Fatal(err)
				}
				configContent = string(content)
			}
		}
	}}

	// When
	app.Run(&mockECRClient{}, commandRunner, map[string]interface{}{"buildx": true}, "123.dkr.ecr.eu-west-1.amazonaws.com/repo", "test-build-id", "test-version")

	// Then
	expected := ""
	for _, registry := range []string{"123.dkr.ecr.eu-west-1.amazonaws.com", "docker.io", "ghcr.io"} {
		expected += "[registry.\"" + registry + "\"]\n  ca = [\"" + caCert + "\"]\n\n"
	}
	if configContent != expected {
		t.Fatalf("unexpected buildkitd config:\n%s\nexpected:\n%s", configContent, expected)
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Fatalf("expected generated buildkitd config %s to be cleaned up", configPath)
	}
	last := commandRunner.commands[len(commandRunner.commands)-1].args
	if !strings.Contains(strings.Join(last, " "), "--secret id=cdflow2-ca,src="+caCert) {
		t.Fatal("expected CA build secret in buildx build:", last)
	}
}

func TestBuildxRunUserBuildkitConfigTakesPrecedence(t *testing.T) {
	// Given
	dir := t.TempDir()
	caCert := writeFile(t, dir, "ca.pem", "cert")
	userConfig := writeFile(t, dir, "buildkitd.toml", "")
	defer app.SetCACertPath(caCert)()
	defer app.SetBuildkitConfigPath(userConfig)()
	commandRunner := &mockCommandRunner{}

	// When
	app.Run(&mockECRClient{}, commandRunner, map[string]interface{}{"buildx": true}, "test-repository", "test-build-id", "test-version")

	// Then
	expected := []string{"buildx", "create", "--bootstrap", "--use", "--name", "container", "--driver", "docker-container", "--buildkitd-config", userConfig}
	if !reflect.DeepEqual(commandRunner.commands[2].args, expected) {
		log.Fatal("unexpected commands:", commandRunner.commands)
	}
}
