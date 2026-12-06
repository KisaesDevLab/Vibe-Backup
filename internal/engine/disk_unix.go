//go:build unix

package engine

import "syscall"

// sameFilesystem reports whether a and b live on the same filesystem
// (device). Bind mounts keep the device of their source, so in the
// container a host folder with no disk mounted on it shows the same
// device as the state folder.
func sameFilesystem(a, b string) (bool, error) {
	var sa, sb syscall.Stat_t
	if err := syscall.Stat(a, &sa); err != nil {
		return false, err
	}
	if err := syscall.Stat(b, &sb); err != nil {
		return false, err
	}
	return sa.Dev == sb.Dev, nil
}

// writableDir reports whether this process may create files in dir.
func writableDir(dir string) bool { return syscall.Access(dir, 0x2 /* W_OK */) == nil }

// sameFS is sameFilesystem, replaceable in tests (a test can't mount a
// second filesystem).
var sameFS = sameFilesystem
