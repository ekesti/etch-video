//go:build (!darwin || ios) && !windows && (!linux || android)

package engine

func init() {
	registerPlatform(unsupportedProbeResult, nil)
}
