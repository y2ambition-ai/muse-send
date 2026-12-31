//go:build darwin

package muse

import "golang.org/x/sys/unix"

const getTermios = unix.TIOCGETA
