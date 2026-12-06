//go:build !unix

package engine

import "errors"

// The image is Linux-only; elsewhere (developer tooling) the fixed mount
// is never treated as a separate disk.
func sameFilesystem(a, b string) (bool, error) { return false, errors.New("unsupported platform") }

func writableDir(string) bool { return false }

var sameFS = sameFilesystem
