//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd

package smartobserve

import "errors"

func lockStore(string, bool) (func(), error) {
	return nil, errors.New("observation storage requires Unix file locking")
}
