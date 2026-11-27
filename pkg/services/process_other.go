//go:build !unix

package services

import "os/exec"

func configureMediaProcess(_ *exec.Cmd) {}
