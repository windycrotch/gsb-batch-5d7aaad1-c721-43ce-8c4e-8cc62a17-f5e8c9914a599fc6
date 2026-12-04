//go:build !linux

package hostnet

func Routes() []string { return nil }
