//go:build windows && amd64

package store

import stoolaplib "github.com/stoolap/stoolap-go/lib/windows_amd64"

func moduleLibDir() string { return stoolaplib.Dir }
