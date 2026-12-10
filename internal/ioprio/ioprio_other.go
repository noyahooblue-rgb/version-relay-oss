//go:build !linux && !windows

package ioprio

func lower() (func(), bool) { return nil, false }
