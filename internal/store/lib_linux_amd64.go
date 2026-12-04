//go:build linux && amd64

package store

import stoolaplib "github.com/stoolap/stoolap-go/lib/linux_amd64"

func moduleLibDir() string { return stoolaplib.Dir }
