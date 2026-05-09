//go:build windows

package main

import "syscall"

func isProcessRunning(pid int) bool {
	const (
		PROCESS_QUERY_INFORMATION = 0x0400
		STILL_ACTIVE              = 259
	)

	h, err := syscall.OpenProcess(PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var exitCode uint32
	if err := syscall.GetExitCodeProcess(h, &exitCode); err != nil {
		return false
	}
	return exitCode == STILL_ACTIVE
}
