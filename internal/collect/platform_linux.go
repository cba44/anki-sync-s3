//go:build linux

package collect

import (
	"fmt"
	"syscall"
)

// diskMeter reports usage of the filesystem holding the sync data — which is
// the volume the operator actually cares about running out of.
func diskMeter(path string) *Meter {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return nil
	}
	total := int64(fs.Blocks) * int64(fs.Bsize)
	used := total - int64(fs.Bavail)*int64(fs.Bsize)
	return meter(used, total)
}

func kernel() string {
	var u syscall.Utsname
	if err := syscall.Uname(&u); err != nil {
		return "unknown"
	}
	return fmt.Sprintf("%s %s (%s)", charsToString(u.Sysname[:]), charsToString(u.Release[:]), charsToString(u.Machine[:]))
}

// Utsname fields are fixed-size C char arrays, which Go surfaces as int8 on
// amd64 and uint8 on arm64 — hence the conversion rather than a direct cast.
func charsToString(ca []int8) string {
	b := make([]byte, 0, len(ca))
	for _, c := range ca {
		if c == 0 {
			break
		}
		b = append(b, byte(c))
	}
	return string(b)
}
