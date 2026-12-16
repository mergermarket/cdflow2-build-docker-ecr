package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go/service/ecr"
	"github.com/aws/aws-sdk-go/service/ecr/ecriface"
	"github.com/docker/distribution/reference"
	"github.com/docker/docker/registry"
)

const (
	cdflowDockerAuthPrefix = "CDFLOW2_DOCKER_AUTH_"
	configErrorOnFindings  = "errorOnFindings"

	// caCertSecretID is the id of the build secret that exposes the CA bundle injected by cdflow2 (when configured) to
	// RUN steps, so that Dockerfiles can opt in with `RUN --mount=type=secret,id=cdflow2-ca ...`.
	caCertSecretID = "cdflow2-ca"
)

// These are variables so that tests can point them at temporary files.
var (
	// buildkitConfigPath is an optional user supplied buildkitd config, mounted by cdflow2 from the host.
	buildkitConfigPath = "/etc/buildkit/buildkitd.toml"
	// caCertPath is where cdflow2 places the CA bundle (CDFLOW2_CA_CERT / CDFLOW2_CA_CERT_FROM_KEYCHAIN) in containers.
	caCertPath = "/etc/cdflow2/ca.pem"
)

type config struct {
	dockerfile string
	context    string
	buildx     bool
	platforms  string
	cacheFrom  string
	cacheTo    string
	secrets    []string
}

// Run runs the build process.
func Run(ecrClient ecriface.ECRAPI, runner CommandRunner, params map[string]interface{}, repository, buildID, version string) (string, error) {
	config, err := getConfig(buildID, params)
	if err != nil {
		return "", fmt.Errorf("error getting config: %w", err)
	}

	fmt.Fprintf(os.Stderr, "- Getting ECR auth token...\n")
	username, password := getCredentials(ecrClient)

	fmt.Fprintf(os.Stderr, "- Authenticating docker client to ECR repository...\n\n")
	fmt.Fprintf(os.Stderr, "$ docker login -u %s --password-stdin %s\n\n", username, repository)
	runner.RunWithInput(password, "docker", "login", "-u", username, "--password-stdin", repository)

	image := repository + ":" + buildID + "-" + version

	attemptToLoginToRegistriesInDockerFile(runner, config)
	fmt.Fprintf(os.Stderr, "\n- Building docker image...\n\n")

	if config.buildx {
		err := buildWithBuildx(config, image, runner)
		if err != nil {
			return "", err
		}
	} else {
		build(config, image, runner)
	}

	data, err := json.Marshal(map[string]string{
		"image":     image,
		"buildx":    strconv.FormatBool(config.buildx),
		"platforms": config.platforms,
	})
	if err != nil {
		log.Printf("error marshalling build result: %s", err)
	}

	return string(data), nil
}

func build(config *config, image string, runner CommandRunner) {
	buildArgs := []string{"build", "-f", config.dockerfile, "-t", image}
	for _, secret := range secretsWithCACert(config.secrets) {
		buildArgs = append(buildArgs, "--secret", secret)
	}
	buildArgs = append(buildArgs, config.context)
	fmt.Fprintf(os.Stderr, "$ docker %s\n\n", strings.Join(buildArgs, " "))
	runner.Run("docker", buildArgs...)

	fmt.Fprintf(os.Stderr, "\n- Pushing docker image...\n\n")
	fmt.Fprintf(os.Stderr, "$ docker push %s\n\n", image)
	runner.Run("docker", "push", image)
}

func buildWithBuildx(config *config, image string, runner CommandRunner) error {
	err := checkBuildxConfig(config)
	if err != nil {
		return err
	}

	qemuInstallArgs := []string{"run", "--privileged", "--rm", "tonistiigi/binfmt", "--install", "all"}

	fmt.Fprintf(os.Stderr, "$ docker %s\n\n", strings.Join(qemuInstallArgs, " "))
	runner.Run("docker", qemuInstallArgs...)

	builderCreateArgs, cleanup := createBuilderCommand(config, image)
	defer cleanup()

	fmt.Fprintf(os.Stderr, "$ docker %s\n\n", strings.Join(builderCreateArgs, " "))
	runner.Run("docker", builderCreateArgs...)

	buildArgs := []string{"buildx", "build", "--push"}

	isContainerdAvailable, _ := checkContainerdImageStoreDriver(runner)
	if isContainerdAvailable {
		buildArgs = append(buildArgs, "--load")
	}

	if config.platforms != "" {
		buildArgs = append(buildArgs, "--platform", config.platforms)
	}

	if config.cacheFrom != "" {
		buildArgs = append(buildArgs, "--cache-from", config.cacheFrom)
	}

	if config.cacheTo != "" {
		buildArgs = append(buildArgs, "--cache-to", config.cacheTo)
	}
	for _, secret := range secretsWithCACert(config.secrets) {
		buildArgs = append(buildArgs, "--secret", secret)
	}

	buildArgs = append(buildArgs, "-f", config.dockerfile, "-t", image, config.context)

	fmt.Fprintf(os.Stderr, "$ docker %s\n\n", strings.Join(buildArgs, " "))
	runner.Run("docker", buildArgs...)

	// Pull image in case it was not loaded from the build, it is requried for trivy scanning
	if !isContainerdAvailable {
		fmt.Fprintf(os.Stderr, "Pulling image %s to local docker daemon...\n\n", image)
		runner.Run("docker", "pull", image)
	}

	return nil
}

// secretsWithCACert adds a build secret exposing the CA bundle injected by cdflow2 (if any), unless the user already
// defined a secret with the same id.
func secretsWithCACert(secrets []string) []string {
	if !fileExists(caCertPath) {
		return secrets
	}
	for _, secret := range secrets {
		if strings.HasPrefix(secret, "id="+caCertSecretID+",") || secret == "id="+caCertSecretID {
			return secrets
		}
	}
	return append(append([]string{}, secrets...), "id="+caCertSecretID+",src="+caCertPath)
}

// createBuilderCommand returns the arguments to create the buildx builder, and a function to clean up any temporary
// files. A user supplied buildkitd config always takes precedence. Otherwise, if cdflow2 injected a CA bundle, a
// buildkitd config is generated so that buildkit (which runs in its own container with its own trust store) trusts it
// for the registries used by the build.
func createBuilderCommand(config *config, image string) ([]string, func()) {
	command := []string{"buildx", "create", "--bootstrap", "--use", "--name", "container", "--driver", "docker-container"}
	noop := func() {}

	if fileExists(buildkitConfigPath) {
		return append(command, "--buildkitd-config", buildkitConfigPath), noop
	}

	if !fileExists(caCertPath) {
		return command, noop
	}

	file, err := os.CreateTemp("", "buildkitd-*.toml")
	if err != nil {
		log.Printf("unable to create buildkitd config for CA bundle: %v", err)
		return command, noop
	}
	cleanup := func() { os.Remove(file.Name()) }
	if _, err := file.WriteString(generateBuildkitConfig(registriesForBuild(config, image))); err != nil {
		log.Printf("unable to write buildkitd config for CA bundle: %v", err)
		file.Close()
		cleanup()
		return command, noop
	}
	if err := file.Close(); err != nil {
		log.Printf("unable to write buildkitd config for CA bundle: %v", err)
		cleanup()
		return command, noop
	}

	return append(command, "--buildkitd-config", file.Name()), cleanup
}

func generateBuildkitConfig(registries []string) string {
	var builder strings.Builder
	for _, registry := range registries {
		fmt.Fprintf(&builder, "[registry.%q]\n  ca = [%q]\n\n", registry, caCertPath)
	}
	return builder.String()
}

// registriesForBuild returns the registries that buildkit talks to: the one we push to and those of any FROM images.
func registriesForBuild(config *config, image string) []string {
	var registries []string
	seen := map[string]bool{}
	add := func(registry string) {
		if registry != "" && !seen[registry] {
			seen[registry] = true
			registries = append(registries, registry)
		}
	}

	if named, err := reference.ParseNormalizedNamed(image); err == nil {
		add(reference.Domain(named))
	}
	add(registry.IndexName)
	for _, from := range dockerfileFromImages(config) {
		if named, err := reference.ParseNormalizedNamed(from); err == nil {
			add(reference.Domain(named))
		}
	}
	return registries
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func checkBuildxConfig(config *config) error {
	if config.cacheFrom != "" {
		if !strings.Contains(config.cacheFrom, "type=gha") {
			return fmt.Errorf("currently only gha cache type supported, got: %s", config.cacheFrom)
		}
	}

	if config.cacheTo != "" {
		if !strings.Contains(config.cacheTo, "type=gha") {
			return fmt.Errorf("currently only gha cache type supported, got: %s", config.cacheTo)
		}
	}

	if config.cacheFrom != "" || config.cacheTo != "" {
		url := os.Getenv("ACTIONS_CACHE_URL")
		cache := os.Getenv("ACTIONS_RUNTIME_TOKEN")

		if url == "" || cache == "" {
			fmt.Fprintf(os.Stderr, "Github authentication parameter(s) missing, gha cache won't be used.\n\n")
		}
	}

	return nil
}

func checkContainerdImageStoreDriver(runner CommandRunner) (bool, error) {
	output, err := runner.RunWithOutput("docker", "info", "-f", "{{.DriverStatus}}")
	if err != nil {
		return false, fmt.Errorf("error running docker info: %s", err)
	}
	if strings.Contains(output, "io.containerd.snapshotter.v1") {
		fmt.Fprintf(os.Stdout, "Containerd image store driver detected.\n")
		return true, nil
	}
	return false, nil
}

func getConfig(buildID string, params map[string]interface{}) (*config, error) {
	result := config{
		dockerfile: "Dockerfile",
		context:    ".",
	}

	dockerFileI, ok := params["dockerfile"]
	if ok {
		result.dockerfile, ok = dockerFileI.(string)
		if !ok {
			return nil, fmt.Errorf("unexpected type for build.%v.params.dockerfile: %T (should be string)", buildID, dockerFileI)
		}
	}

	contextI, ok := params["context"]
	if ok {
		result.context, ok = contextI.(string)
		if !ok {
			return nil, fmt.Errorf("unexpected type for build.%v.params.context: %T (should be string)", buildID, contextI)
		}
	}

	buildxI, ok := params["buildx"]
	if ok {
		result.buildx, ok = buildxI.(bool)
		if !ok {
			return nil, fmt.Errorf("unexpected type for build.%v.params.buildx: %T (should be bool)", buildID, buildxI)
		}
	}

	platformsI, ok := params["platforms"]
	if ok {
		result.platforms, ok = platformsI.(string)
		if !ok {
			return nil, fmt.Errorf("unexpected type for build.%v.params.platforms: %T (should be string)", buildID, platformsI)
		}
	}

	cacheFromI, ok := params["cache-from"]
	if ok {
		result.cacheFrom, ok = cacheFromI.(string)
		if !ok {
			return nil, fmt.Errorf("unexpected type for build.%v.params.cache-from: %T (should be string)", buildID, cacheFromI)
		}
	}

	cacheToI, ok := params["cache-to"]
	if ok {
		result.cacheTo, ok = cacheToI.(string)
		if !ok {
			return nil, fmt.Errorf("unexpected type for build.%v.params.cache-to: %T (should be string)", buildID, cacheToI)
		}
	}
	secrets, ok := params["secrets"]
	if ok {
		for _, secret := range secrets.([]interface{}) {
			result.secrets = append(result.secrets, secret.(string))
		}
		if !ok {
			return nil, fmt.Errorf("unexpected type for build.%v.params.secrets: %T (should be []string)", buildID, secrets)
		}
	}

	return &result, nil
}

func getCredentials(ecrClient ecriface.ECRAPI) (string, string) {
	result, err := ecrClient.GetAuthorizationToken(&ecr.GetAuthorizationTokenInput{})
	if err != nil {
		log.Fatal(err)
	}
	auth := result.AuthorizationData[0]
	data, err := base64.StdEncoding.DecodeString(*auth.AuthorizationToken)
	if err != nil {
		log.Fatal(err)
	}
	credentials := strings.Split(string(data), ":")
	return credentials[0], credentials[1]
}

func attemptToLoginToRegistriesInDockerFile(runner CommandRunner, config *config) {
	cwd, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}
	dockerfile, err := os.Open(cwd + "/" + config.dockerfile)
	if err != nil {
		log.Print(err)
		return
	}
	defer dockerfile.Close()

	seen := map[string]bool{}
	for _, image := range parseFromImages(dockerfile) {
		if image.Err != nil {
			fmt.Fprintf(os.Stderr, "- Unable to expand the variables in 'FROM %s': %v.\n", image.Ref, image.Err)
			fmt.Fprintf(os.Stderr, "Using it as written to work out which registry it is from.\n\n")
		}

		username, password, imageRegistry := getRegistryAuth(image.Ref)
		if seen[imageRegistry] {
			continue
		}
		seen[imageRegistry] = true

		if len(username) > 0 && len(password) > 0 {
			fmt.Fprintf(os.Stderr, "- Found credentials for registry %s. Attempting to login...\n\n", imageRegistry)
			runner.RunWithInput(password, "docker", "login", "-u", username, "--password-stdin", imageRegistry)
		} else {
			fmt.Fprintf(os.Stderr, "- Auth credentials not found for registry '%s'.\n", imageRegistry)
			fmt.Fprintf(os.Stderr, "Access to this registry will be without auth.\n")
			fmt.Fprintf(os.Stderr, "Set the appropriate environment variables if auth is required.\n\n")
		}
	}
}

// dockerfileFromImages returns the image references of the FROM lines in the Dockerfile, with ARG variables expanded.
func dockerfileFromImages(config *config) []string {
	cwd, err := os.Getwd()
	if err != nil {
		return nil
	}
	dockerfile, err := os.Open(cwd + "/" + config.dockerfile)
	if err != nil {
		return nil
	}
	defer dockerfile.Close()

	var images []string
	for _, image := range parseFromImages(dockerfile) {
		images = append(images, image.Ref)
	}
	return images
}

func getRegistryAuth(image string) (username, password, imageRegistry string) {
	username, password, imageRegistry, err := getRegistryCredentials(image)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Unable to get registry credentials, fallback to legacy method: %v\n\n", err)
	}

	if username == "" || password == "" {
		username, password, imageRegistry = getRegistryCredentialsLegacy(image)
	}

	return username, password, imageRegistry
}

func getRegistryCredentials(image string) (username, password, imageRegistry string, err error) {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return "", "", "", err
	}

	imageRegistry = reference.Domain(named)
	registryEnv := strings.ToUpper(
		strings.NewReplacer(
			".", "_",
			":", "_",
			"-", "_",
		).Replace(imageRegistry),
	)

	return os.Getenv(cdflowDockerAuthPrefix + registryEnv + "_USERNAME"), os.Getenv(cdflowDockerAuthPrefix + registryEnv + "_PASSWORD"), imageRegistry, nil
}

func getRegistryCredentialsLegacy(image string) (username, password, imageRegistry string) {
	imageRegistry = registry.IndexHostname
	if first, _, hasPath := strings.Cut(image, "/"); strings.Count(image, "/") > 1 || (hasPath && looksLikeRegistryHost(first)) {
		imageRegistry = first
	}

	registryEnv := strings.ToUpper(
		strings.NewReplacer(
			".", "_",
			":", "_",
			"-", "_",
		).Replace(imageRegistry),
	)

	return os.Getenv(cdflowDockerAuthPrefix + registryEnv + "_USERNAME"), os.Getenv(cdflowDockerAuthPrefix + registryEnv + "_PASSWORD"), imageRegistry
}

// looksLikeRegistryHost reports whether the first part of an image reference is a registry host rather than a Docker
// Hub user or organisation. This is the rule Docker itself uses: it contains a "." or a ":", or is "localhost".
func looksLikeRegistryHost(first string) bool {
	return strings.ContainsAny(first, ".:") || first == "localhost"
}
