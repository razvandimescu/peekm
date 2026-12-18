//go:build freebsd || openbsd || netbsd || dragonfly || darwin

package main

import (
	"math"
	"syscall"
)

// watchEntryLimit is the number of entries the tree watcher may cover. kqueue
// holds a file descriptor and a vnode for each one. All processes share the
// vnode table. macOS can panic when it is full.
func watchEntryLimit() int {
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		return 0
	}
	vnodes, err := syscall.SysctlUint32("kern.maxvnodes")
	if err != nil {
		vnodes = math.MaxUint32
	}
	return entryLimit(uint64(lim.Cur), uint64(vnodes))
}
