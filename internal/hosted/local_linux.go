package hosted

import (
	"os/exec"
	"syscall"
)

func configureParentExit(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}
