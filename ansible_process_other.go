//go:build !unix

package main

import "os/exec"

func configureAnsibleProcess(cmd *exec.Cmd) {}
