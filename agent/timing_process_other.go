//go:build !linux && !darwin

package agent

import "time"

func observeProcessExit(int) <-chan time.Time { return nil }
