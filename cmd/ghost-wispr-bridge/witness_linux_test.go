package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// usableCPUs gives the CPUs that this process may use.
func usableCPUs() ([]int, error) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		return nil, err
	}
	var cpus []int
	for cpu := 0; len(cpus) < set.Count(); cpu++ {
		if set.IsSet(cpu) {
			cpus = append(cpus, cpu)
		}
	}
	return cpus, nil
}

// stayOnCPU keeps the calling thread on one CPU.
func stayOnCPU(cpu int) error {
	var set unix.CPUSet
	set.Set(cpu)
	return unix.SchedSetaffinity(0, &set)
}

// sleepThread sleeps in the kernel, on the CPU that the thread is on. After
// time.Sleep another thread wakes this one, from another CPU.
func sleepThread(d time.Duration) {
	ts := unix.NsecToTimespec(int64(d))
	_ = unix.Nanosleep(&ts, nil)
}

// letChildrenWatch lets the processes that this one starts read what its
// threads wait in. Where Linux has the security module Yama, as Ubuntu does, a
// process may else read that of its own children alone.
func letChildrenWatch() { _ = unix.Prctl(unix.PR_SET_PTRACER, uintptr(os.Getpid()), 0, 0, 0) }

// TestTheWitnessMayReadWhatAThreadWaitsIn holds that a process which the
// tests' one started, as the witness is, may read what its threads wait in.
func TestTheWitnessMayReadWhatAThreadWaitsIn(t *testing.T) {
	out, err := exec.Command("cat", fmt.Sprintf("/proc/%d/syscall", os.Getpid())).CombinedOutput()
	if err == nil {
		return
	}
	scope, _ := os.ReadFile("/proc/sys/kernel/yama/ptrace_scope")
	if s := strings.TrimSpace(string(scope)); s == "2" || s == "3" {
		t.Skipf("this machine lets only its administrator read it, or nobody: ptrace_scope is %s", s)
	}
	t.Fatalf("read what a thread waits in: %v, %s", err, out)
}
