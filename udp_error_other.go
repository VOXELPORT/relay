//go:build !windows

package main

import (
	"errors"
	"syscall"
)

const datagramTooLarge = syscall.EMSGSIZE

func isMessageTooLarge(err error) bool { return errors.Is(err, datagramTooLarge) }
