//go:build !linux && !darwin && !freebsd && !windows

package main

import (
	"fmt"
	"runtime"
)

func currentModulePath() (string, error) {
	return "", fmt.Errorf("plugin module path is not supported on %s", runtime.GOOS)
}
