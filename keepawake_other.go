//go:build !darwin && !linux && !windows

package main

// keepAwake: nothing to do on other systems.
func keepAwake(on bool) {}
