//go:build !linux && !darwin && !windows

package main

func memoryCritical() (bool, string) { return false, "" }

func lastResort(pid int) {}

func metalPressureUnsafe(info NodeInfo) (bool, string) { return false, "" }
