//go:build !unix

package main

import "syscall"

// 非 unix 平台：os/signal 用户级注册机制不适用（main 检测后直接 ALL PASS）。

func signalSupported() bool { return false }

func sig1() syscall.Signal { return 0 }

func sig2() syscall.Signal { return 0 }

func killSelf(sig syscall.Signal) error { return nil }
