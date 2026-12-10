//go:build linux

package ioprio

const ioprioClassIdle = 3

func lower() (func(), bool) { return nil, false }

func currentClass() int { return -1 }
