package main

import (
	"errors"
	"syscall"
)

const datagramTooLarge = syscall.Errno(10040) // Winsock WSAEMSGSIZE
func isMessageTooLarge(err error) bool        { return errors.Is(err, datagramTooLarge) }
