//go:build !linux

package hosted

import "os/exec"

func configureParentExit(_ *exec.Cmd) {}
