//go:build unix

package main

import (
	"os"
	"syscall"
)

func signalSupported() bool { return true }

func sig1() syscall.Signal { return syscall.SIGUSR1 }

func sig2() syscall.Signal { return syscall.SIGUSR2 }

func killSelf(sig syscall.Signal) error {
	return syscall.Kill(os.Getpid(), sig)
}
