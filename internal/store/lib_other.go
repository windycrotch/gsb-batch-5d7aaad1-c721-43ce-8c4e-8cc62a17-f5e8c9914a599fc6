//go:build !(darwin && arm64) && !(linux && amd64) && !(windows && amd64)

package store

// No library ships for this system; STOOLAP_LIB must name one.
func moduleLibDir() string { return "" }
