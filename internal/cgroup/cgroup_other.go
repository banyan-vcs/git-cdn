//go:build !linux

package cgroup

import (
	"os"
	"os/exec"
)

func Setup(Config) (*Manager, error) { return nil, ErrUnsupported }

func (g *group) Start(*exec.Cmd) error { return ErrUnsupported }

func forkPlacementUnsupported(error) bool { return false }

func writeHint(error, string) string { return "" }

func closeDir(int) error { return nil }

// removeGroup removes a directory that stands in for a control group.
func removeGroup(dir string) error { return os.RemoveAll(dir) }
