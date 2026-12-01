//go:build windows

package sidebar

import "os/exec"

func applyHeadlessProcAttr(_ *exec.Cmd) {}
