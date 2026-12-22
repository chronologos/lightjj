package main

import (
	"os"

	"github.com/chronologos/lightjj/internal/runner"
)

// copyOver replaces the contents of the existing regular file dst with src's.
// Called by jj (see jj.ResolveApply), which has just created dst.
func copyOver(src, dst string) error {
	fi, err := os.Lstat(dst)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	f, err := runner.RewriteChecked(dst, fi)
	if err != nil {
		return err
	}
	return runner.WriteAndClose(f, data)
}
