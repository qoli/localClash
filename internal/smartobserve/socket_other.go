//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd

package smartobserve

import (
	"errors"
	"net"
)

func LiveSocket(string, bool) (string, error) {
	return "", errors.New("live collector requires Unix sockets")
}
func ListenLive(string) (net.Listener, func(), error) {
	return nil, nil, errors.New("live collector requires Unix sockets")
}
