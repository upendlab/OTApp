//go:build !windows && !linux && !darwin && !freebsd

package handler

import "errors"

var errUnsupportedDisk = errors.New("disk statistics unavailable")

func freeSpace(string) (uint64, error) { return 0, errUnsupportedDisk }
