//go:build !unix

package hub

import "errors"

func lock(string) (func(), error) {
	return nil, errors.New("Hub bundles run on Linux; installing them is not available on this operating system")
}

func freeBytes(string) int64 { return -1 }
