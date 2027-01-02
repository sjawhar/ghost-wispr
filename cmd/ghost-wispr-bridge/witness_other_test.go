//go:build !linux

package main

import "time"

// Outside Linux the witness has one heartbeat, on no CPU of its own.

func usableCPUs() ([]int, error) { return []int{0}, nil }

func stayOnCPU(int) error { return nil }

func sleepThread(d time.Duration) { time.Sleep(d) }

func letChildrenWatch() {}
