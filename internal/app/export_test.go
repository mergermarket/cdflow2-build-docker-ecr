package app

// SetCACertPath overrides the location of the cdflow2 CA bundle, returning a function that restores it.
func SetCACertPath(path string) func() {
	previous := caCertPath
	caCertPath = path
	return func() { caCertPath = previous }
}

// SetBuildkitConfigPath overrides the location of the user supplied buildkitd config, returning a function that restores it.
func SetBuildkitConfigPath(path string) func() {
	previous := buildkitConfigPath
	buildkitConfigPath = path
	return func() { buildkitConfigPath = previous }
}
