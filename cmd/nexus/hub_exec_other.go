//go:build !unix

package main

import "errors"

func execLauncher(string, []string) error {
	return errors.New("Hub bundles run on Linux")
}
