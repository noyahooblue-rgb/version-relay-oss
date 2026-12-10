//go:build windows

package ioprio

func lower() (func(), bool) { return nil, false }

func inBackground() bool { return false }
