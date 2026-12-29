//go:build !linux && !darwin

package socket

import "errors"

func peerOf(int) (int, error) {
	return 0, errors.New("this system cannot name the peer of a socket")
}
