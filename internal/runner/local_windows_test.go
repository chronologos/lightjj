package runner

import (
	"path/filepath"
	"syscall"
)

func init() { otherNames = shortName }

// shortName returns the other name Windows keeps for path, if it keeps one
// that differs.
func shortName(path string) []string {
	long, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil
	}
	buf := make([]uint16, syscall.MAX_PATH)
	n, err := syscall.GetShortPathName(long, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		return nil
	}
	short := filepath.Base(syscall.UTF16ToString(buf[:n]))
	if short == filepath.Base(path) {
		return nil
	}
	return []string{short}
}
