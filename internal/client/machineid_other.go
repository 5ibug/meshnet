//go:build (!linux && !darwin && !windows) || ios

package client

func osMachineID() string { return "" }
