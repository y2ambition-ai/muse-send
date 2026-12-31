//go:build linux

package muse

import "golang.org/x/sys/unix"

const getTermios = unix.TCGETS
