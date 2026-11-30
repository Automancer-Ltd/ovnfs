//go:build !darwin

package main

import "errors"

// waitExit fails: only macOS daemons start a guardian (startGuardian), since
// a FUSE or WinFsp mount fails its calls once its daemon is gone.
func waitExit(pid int) error {
	return errors.New("no guardian on this system")
}
