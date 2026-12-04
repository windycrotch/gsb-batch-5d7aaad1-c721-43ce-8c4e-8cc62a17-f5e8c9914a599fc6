//go:build darwin && arm64

package store

import stoolaplib "github.com/stoolap/stoolap-go/lib/darwin_arm64"

func moduleLibDir() string { return stoolaplib.Dir }
